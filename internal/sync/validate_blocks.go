package sync

import (
	"bytes"
	"context"
	"fmt"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"
	"go.opencensus.io/trace"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/log"
)

var ErrOptimisticParent = errors.New("parent of the block is optimistic")

// validateBlockPubSub checks that the incoming block has a valid BLS signature.
// Blocks that have already been seen are ignored. If the BLS signature is any valid signature,
// this method rebroadcasts the message.
func (s *Service) validateBlockPubSub(ctx context.Context, pid peer.ID, msg *pubsub.Message) (pubsub.ValidationResult, error) {
	receivedTime := time.Now()

	// Validation runs on publish (not just subscriptions), so we should approve
	// any message from ourselves.
	if pid == s.cfg.p2p.PeerID() {
		return pubsub.ValidationAccept, nil
	}

	// We should not attempt to process blocks until fully synced, but propagation is OK.
	if s.cfg.initialSync.Syncing() {
		return pubsub.ValidationIgnore, nil
	}

	ctx, span := trace.StartSpan(ctx, "sync.validateBlockPubSub")
	defer span.End()

	if s.profile1Chain() {
		res, err := s.validateBlockProfile1(ctx, pid, msg)
		if res == pubsub.ValidationAccept {
			blockVerificationGossipSummary.Observe(float64(time.Since(receivedTime).Milliseconds()))
		}
		return res, err
	}

	m, err := s.decodePubsubMessage(msg)
	if err != nil {
		return pubsub.ValidationReject, errors.Wrap(err, "Could not decode message")
	}

	// A duplicate of a block already stored, or being imported from the
	// direct push, is ignored on its header alone -- before the full decode
	// of its transactions under validateBlockLock and the second import it
	// used to reach.
	if raw, ok := m.(*rawSSZBytes); ok {
		if h, perr := peekBlockHeader(raw.data); perr == nil && h.Number != nil {
			hh := h.Hash()
			if _, busy := s.pushInflight.Load(hh); busy {
				return pubsub.ValidationIgnore, nil
			}
			if s.cfg.chain.HasBlock(hh, h.Number.Uint64()) {
				return pubsub.ValidationIgnore, nil
			}
		}
	}

	s.validateBlockLock.Lock()
	defer s.validateBlockLock.Unlock()

	// Block gossip travels as RLP (see decodePubsubMessage); decode the raw
	// carrier into a *block.Block. The block hash is keccak(rlp(header)), so the
	// decoded block recomputes the identical hash.
	raw, ok := m.(*rawSSZBytes)
	if !ok {
		return pubsub.ValidationReject, errors.New("gossip block message is not a raw RLP carrier")
	}

	iBlock := new(block.Block)
	if err = rlp.DecodeBytes(raw.data, iBlock); err != nil {
		return pubsub.ValidationReject, errors.Wrap(err, "could not RLP-decode gossip block")
	}

	iHeader, iBody := iBlock.Header(), iBlock.Body()
	header, ok := iHeader.(*block.Header)
	if !ok {
		return pubsub.ValidationReject, errors.New("msg.header is not block.Header")
	}
	if _, ok = iBody.(*block.Body); !ok {
		return pubsub.ValidationReject, errors.New("msg.body is not block.Body")
	}
	headerNumber, err := requireHeaderNumber(header, "header number unavailable")
	if err != nil {
		return pubsub.ValidationReject, err
	}

	blockHash := header.Hash()
	if s.cfg.chain.HasBlock(blockHash, headerNumber.Uint64()) {
		return pubsub.ValidationIgnore, nil
	}
	if s.hasBadBlock(blockHash) {
		return pubsub.ValidationReject, fmt.Errorf("received known bad block %#x", blockHash)
	}

	// Check if parent is a bad block and then reject the block.
	if s.hasBadBlock(header.ParentHash) {
		s.setBadBranch(ctx, iBlock)
		err := fmt.Errorf("received block with hash %#x that has an invalid parent %#x", blockHash, header.ParentHash)
		log.Debug("Received block with an invalid parent", "err", err)
		return pubsub.ValidationReject, err
	}

	if err := captureArrivalTimeMetric(header.Time, time.Now(), s.futureTolerance()); err != nil {
		log.Debug("Ignored block: could not capture arrival time metric", "err", err)
		return pubsub.ValidationIgnore, nil
	}

	// If the parent is unknown, the block is an orphan. Accept it so
	// blockSubscriber can queue it as a future block via AddFutureBlock.
	// This avoids rejecting legitimate blocks during rapid gossip bursts
	// where the parent may arrive moments later.

	// Hand the RLP-decoded block straight to blockSubscriber (the pipeline now
	// passes ValidatorData as any). This drops the former block->proto->block
	// round-trip — a residual proto dependency that also silently discarded
	// RLP-only header fields such as the EIP-7928 BlockAccessListHash, which would
	// have changed the reconstructed hash once the BAL fork activates.
	msg.ValidatorData = iBlock

	log.Debug("Received block")

	blockVerificationGossipSummary.Observe(float64(time.Since(receivedTime).Milliseconds()))
	return pubsub.ValidationAccept, nil
}

// hasBadBlock returns true if the block is marked as a bad block.
func (s *Service) hasBadBlock(root types.Hash) bool {
	s.forgetBadBlocks()
	s.badBlockLock.RLock()
	defer s.badBlockLock.RUnlock()
	_, seen := s.badBlockCache.Get(root)
	return seen
}

// setBadBlock marks the block as bad in the cache, unless the context is cancelled.
func (s *Service) setBadBlock(ctx context.Context, root types.Hash) {
	s.setBadBlockIf(ctx, root, func() bool { return true })
}

// setBadBlockIf asks still under the lock.
func (s *Service) setBadBlockIf(ctx context.Context, root types.Hash, still func() bool) {
	if n := s.cfg.blockImportNotifier; n != nil {
		n.NotifyBlockRejected(root)
	}
	s.badBlockLock.Lock()
	defer s.badBlockLock.Unlock()
	if ctx.Err() != nil || !still() {
		return
	}
	log.Debug("Inserting in invalid block cache", "root", root)
	s.badBlockCache.Add(root, true)
}

// futureTolerance is the number of seconds above floor(now) a gossiped header
// time may carry. Profile 1 uses B4's vote-time bound so a block a proposer
// may validly vote on is not dropped by gossip; other chains keep zero.
func (s *Service) futureTolerance() uint64 {
	if s.profile1Chain() {
		return hotstuff.Profile1ClockSkew
	}
	return 0
}

// captureArrivalTimeMetric records the block propagation latency. It errors
// when headerTime > floor(now) + tolerance; a header inside the tolerance is
// accepted and its negative elapsed time is clamped to 0 for the metric.
func captureArrivalTimeMetric(headerTime uint64, now time.Time, tolerance uint64) error {
	secs := now.Unix()
	if secs < 0 {
		secs = 0
	}
	if limit := uint64(secs) + tolerance; headerTime > limit {
		return fmt.Errorf("the block is a future block, time is %s, limit %d", time.Unix(int64(headerTime), 0).Format(time.RFC3339), limit)
	}
	elapsed := now.Sub(time.Unix(int64(headerTime), 0))
	if elapsed < 0 {
		elapsed = 0
	}
	ms := float64(elapsed / time.Millisecond)
	arrivalBlockPropagationHistogram.Observe(ms)
	arrivalBlockPropagationGauge.Set(ms)
	return nil
}

// maxHeaderBytes is above the encoding of any header a chain here takes.
const maxHeaderBytes = 16 << 10

// peekHeadOfBlock is peekBlockHeader for the first bytes of an encoded block of
// total bytes. It reads up to maxHeaderBytes of a header.
func peekHeadOfBlock(head []byte, total uint64) (*block.Header, error) {
	st := rlp.NewStream(bytes.NewReader(head), total)
	if _, err := st.List(); err != nil {
		return nil, err
	}
	kind, size, err := st.Kind()
	if err != nil {
		return nil, err
	}
	if kind != rlp.List || size > maxHeaderBytes {
		return nil, fmt.Errorf("no header in the block (%v of %d bytes)", kind, size)
	}
	h := new(block.Header)
	if err := st.Decode(h); err != nil {
		return nil, err
	}
	return h, nil
}

// peekBlockHeader decodes only the header of an RLP-encoded block (the first
// element of the block list), leaving the transactions undecoded.
func peekBlockHeader(data []byte) (*block.Header, error) {
	st := rlp.NewStream(bytes.NewReader(data), uint64(len(data)))
	if _, err := st.List(); err != nil {
		return nil, err
	}
	var h block.Header
	if err := st.Decode(&h); err != nil {
		return nil, err
	}
	return &h, nil
}

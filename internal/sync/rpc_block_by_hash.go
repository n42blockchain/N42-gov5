// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/log"
)

// blockByHashStreamHandler serves a single block requested by its 32-byte hash.
// It is the server side of fetch-on-miss: a follower that received a HotStuff
// Proposal but not the referenced block (its direct push was dropped) asks a
// peer for the block here so it can import and cast its import-gated vote.
func (s *Service) blockByHashStreamHandler(stream network.Stream) {
	defer func() { _ = stream.Close() }()

	SetStreamReadDeadline(stream, ttfbTimeout)
	var hb [32]byte
	if _, err := io.ReadFull(stream, hb[:]); err != nil {
		return
	}
	hash := types.BytesToHash(hb[:])
	if s.profile1Chain() {
		s.serveBlockByHash(stream, hash)
		return
	}
	SetStreamWriteDeadline(stream, defaultWriteDuration)
	leave, ok := s.hashSends.enter(stream.Conn().RemotePeer(), maxOtherBlocks)
	if !ok {
		writeErrorResponseToStream(blockByHashMissCode(), "too many answers are being sent", stream, s.cfg.p2p)
		return
	}
	defer leave()
	blk, err := s.cfg.chain.GetBlockByHash(hash)
	if err != nil || blk == nil {
		log.Debug("block by hash: not found locally", "hash", hash.Hex()[:12])
		// Say so explicitly instead of silently closing: a bare close makes the
		// requester read a naked EOF ("failed to read status code from first
		// chunk"), indistinguishable from a real transport fault — and since
		// the fetch fans out to every peer while typically only the leader has
		// the block, the log drowned in phantom EOF errors.
		writeErrorResponseToStream(blockByHashMissCode(), "block not found", stream, s.cfg.p2p)
		return
	}
	// Debug, not Info: this fires once PER PEER PER FAN-OUT of a single
	// fetch-on-miss, so at Info a single wedged requester re-fetching in a
	// loop turned every healthy peer's run.log into a sustained multi-MB/s
	// write stream (observed live: 7/7 nodes' logs ballooning in lockstep).
	log.Debug("block by hash: serving", "reqHash", hash.Hex()[:12], "blkHash", blk.Hash().Hex()[:12], "number", blk.Number64().Uint64())
	s.sendBlockByHash(stream, hash, blk, func(uint64) {})
}

// serveBlockByHash is blockByHashStreamHandler on profile 1: the answers have places
// (hashAnswers), taken before the block is read, and a time by their length, and their
// bytes are counted with those of the ranges. Whether the block is here is looked up
// first, so to say no takes no place, and has another code than to be busy.
func (s *Service) serveBlockByHash(stream network.Stream, hash types.Hash) {
	SetStreamWriteDeadline(stream, defaultWriteDuration)
	missing := func() {
		log.Debug("block by hash: not found locally", "hash", hash.Hex()[:12])
		writeErrorResponseToStream(blockByHashMissCode(), "block not found", stream, s.cfg.p2p)
	}
	if h, err := s.cfg.chain.GetHeaderByHash(hash); err != nil || h == nil {
		missing()
		return
	}
	pid := stream.Conn().RemotePeer()
	member, full := s.ListedMember(pid), s.bodies.full()
	var place *hashAnswer
	for end := time.Now().Add(hashAnswerWait); ; time.Sleep(fetchRoomRetry) {
		// Both at once: a request that waited for a place has to have the bytes then.
		if s.rateLimiter.answerRoom(pid) {
			if place = s.hashAnswers.enter(pid, member, full); place != nil {
				break
			}
		}
		if time.Now().After(end) || s.ctx.Err() != nil {
			log.Debug("block by hash: no place for the answer", "hash", hash.Hex()[:12], "peer", pid)
			writeErrorResponseToStream(responseCodeServerError, "server busy", stream, s.cfg.p2p)
			return
		}
	}
	defer s.hashAnswers.leave(place)
	blk, err := s.cfg.chain.GetBlockByHash(hash)
	if err != nil || blk == nil {
		missing()
		return
	}
	s.sendBlockByHash(stream, hash, blk, func(size uint64) {
		s.hashAnswers.set(place, size)
		s.rateLimiter.addAnswer(pid, size)
	})
}

// sendBlockByHash sends the answer and gives it a time by its length, which made gets.
func (s *Service) sendBlockByHash(stream network.Stream, hash types.Hash, blk block.IBlock, made func(size uint64)) {
	data, err := encodeBlockChunkPayload(blk)
	if err == nil {
		made(uint64(len(data)))
		to := readOnWriter{stream, time.Now().Add(v11ChunkTimeout(len(data)))}
		err = writeEncodedBlockChunk(to, s.cfg.chain.GenesisBlock().Hash(), blk, data)
	}
	if err != nil {
		log.Debug("block by hash: write failed", "hash", hash.Hex()[:12], "err", err)
		_ = stream.Reset()
	}
}

// FetchBlockByHash requests a block by hash from all connected peers and imports
// the first valid response, then notifies the consensus engine. This is the
// client side of fetch-on-miss, invoked when the engine asks to execute a
// proposed block we don't yet have. Implements hotstuff.BlockFetcher.
func (s *Service) FetchBlockByHash(hash types.Hash) { s.fetchBlockByHash(hash, anyView, nil) }

// FetchForCommittedHead is FetchBlockByHash for a block whose header the committed
// head rule misses. At or below the committed head it is not imported: such a block
// is on the chain already, or beside a committed one. The rule gets its header. Above it
// the rule gets the header first and says whether the block may be imported. Where
// nobody takes headers, on a node without a consensus service or before it is set, it is
// FetchBlockByHash: the import finds a block beside the committed chain.
func (s *Service) FetchForCommittedHead(hash types.Hash) {
	n, ok := s.importNotifier().(CommittedHeaderNotifier)
	if !ok {
		s.FetchBlockByHash(hash)
		return
	}
	s.fetchBlockByHash(hash, anyView, func(blk block.IBlock) bool {
		if !s.underCommittedHead(blk) {
			holder, ok := n.(CommittedBlockHolder)
			if !ok {
				return false
			}
			hold, follow := holder.HoldCommittedBlock(blk.Header())
			if follow {
				s.observeCatchUpBlock(hash, blk.Number64().Uint64())
			}
			return hold
		}
		n.NotifyCommittedHeader(blk.Header())
		return true
	})
}

// underCommittedHead reports whether blk is at or below the committed head.
func (s *Service) underCommittedHead(blk block.IBlock) bool {
	src, ok := s.cfg.chain.(committedHeadSource)
	if !ok {
		return false
	}
	committed, _, marked, err := src.HotStuffCommittedHead()
	return err == nil && marked && blk.Number64().Uint64() <= committed
}

// FetchProposedBlock is FetchBlockByHash for the block a proposal of view
// names: a block with a header view above it is not stored (rule 5e).
func (s *Service) FetchProposedBlock(hash types.Hash, view uint64) {
	s.fetchBlockByHash(hash, view, nil)
}

// fetchBlockByHash fetches a block and imports it. A block that take reports as taken
// is not imported; take may be nil.
func (s *Service) fetchBlockByHash(hash types.Hash, maxView uint64, take func(block.IBlock) bool) {
	taken := func(blk block.IBlock) bool { return take != nil && take(blk) }
	if s.hasBadBlock(hash) {
		log.Debug("fetch-on-miss: dropping known bad block", "hash", hash.Hex()[:12])
		return
	}
	// The body waits here because the block was not named: no need to fetch.
	if blk := s.takeWaiting(hash, maxView); blk != nil {
		if taken(blk) {
			return
		}
		go func() {
			s.importAncestors(blk)
			s.deferredCheck(blk)
			s.alignAndImport(blk, maxView)
		}()
		return
	}
	// Already have the block BODY: don't just return — the caller needs it
	// APPLIED. On a branch switch the whole ancestor sub-branch may already be
	// in the DB from earlier rounds but never executed onto the world state.
	// Align SYNCHRONOUSLY along the parent chain in ONE pass: walk back until
	// a block imports (its parent is applied — the unwind-on-switch import
	// path reverts the sibling branch), then replay descendants in order.
	// Doing this asynchronously per block (the previous behavior) let several
	// stale same-height candidates' retries tug the applied head between
	// sibling branches every 2s, so the CURRENT proposal's parent never
	// stayed aligned long enough for its import to succeed.
	// Per-hash rate limit, covering BOTH paths below: the engine asks once for
	// each proposal it accepts, again with its own Timeouts for the blocks of
	// withheld certificates and restored commits, and other callers ask for the
	// same hashes. The remote path fans out to EVERY connected peer — a node
	// wedged on one unimportable block hammered the same hashes 1.5M times in
	// a few hours, network spam plus a serve-log line on all six peers per
	// copy. The local path spawns an alignAndImport per call — the same wedge
	// re-ran the discontinuity realign (an MDBX-write + log line each time)
	// in a tight loop for hours. One attempt per fetchMissInterval per hash
	// keeps liveness (retries still land every interval) and caps both.
	// A fetch that may take the block without an import has its own limit: neither
	// kind does the other's work.
	key := fetchMissKey{hash, take != nil}
	s.fetchMissLock.Lock()
	// A higher limit goes through: the copy may just have been refused for its
	// header view, and now a certificate or a later proposal names the block.
	if last, ok := s.fetchMissCache.Get(key); ok && time.Since(last.at) < fetchMissInterval && maxView <= last.maxView {
		s.fetchMissLock.Unlock()
		return
	}
	s.fetchMissCache.Add(key, fetchMiss{at: time.Now(), maxView: maxView})
	s.fetchMissLock.Unlock()
	if blk, _ := s.cfg.chain.GetBlockByHash(hash); blk != nil {
		if taken(blk) {
			return
		}
		s.observeCatchUpBlock(hash, blk.Number64().Uint64())
		go s.alignStored(hash, maxView)
		return
	}
	if s.profile1Chain() {
		road := roadEngine
		if take != nil {
			road = roadHeader
		}
		f := s.joinFetch(hash, road, fetchWant{maxView: maxView, take: take})
		defer f.release()
		s.askPeers(f)
		return
	}
	protoID := protocol.ID(p2p.RPCBlockByHashTopicV1 + s.cfg.p2p.Encoding().ProtocolSuffix())
	say := log.Info
	if take != nil {
		say = log.Debug // asked every few seconds; the committed head rule says it once
	}
	say("fetch-on-miss: requesting block", "hash", hash.Hex()[:12], "peers", len(s.cfg.p2p.Peers().Connected()))
	for _, pid := range s.cfg.p2p.Peers().Connected() {
		go func(pid peer.ID) {
			ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
			defer cancel()
			stream, err := s.cfg.p2p.Host().NewStream(ctx, pid, protoID)
			if err != nil {
				return
			}
			defer func() { _ = stream.Close() }()
			if _, err := stream.Write(hash[:]); err != nil {
				return
			}
			// Do NOT CloseWrite: the handler reads exactly 32 bytes (io.ReadFull)
			// then writes the block back on the same stream. Closing the write half
			// here tears the stream down before the response can be read (observed
			// as "read status code: EOF").
			blk, err := ReadChunkedBlock(stream, s.cfg.p2p, true)
			if err != nil {
				// Debug: with the fan-out, most peers legitimately answer
				// "block not found" — only aggregate failure is interesting.
				log.Debug("fetch-on-miss: read failed", "hash", hash.Hex()[:12], "err", err)
				return
			}
			if blk.Hash() != hash {
				log.Info("fetch-on-miss: hash mismatch", "want", hash.Hex()[:12], "got", blk.Hash().Hex()[:12])
				return // peer returned the wrong block
			}
			if taken(blk) {
				return
			}
			// Before this copy keeps those of the other peers out.
			if !s.headerViewAtMost("fetch", blk, maxView) || !s.bodyFits("fetch", blk) {
				return
			}
			// Every connected peer answers the same request with its own copy;
			// importing them all decodes the block once per copy, and each
			// copy waits on the chain lock holding its decoded transactions
			// (S97: 108 such goroutines on a thrashing node). One import per
			// hash at a time; a later retry comes through the rate limit.
			if _, busy := s.fetchAligning.LoadOrStore(hash, struct{}{}); busy {
				return
			}
			defer s.fetchAligning.Delete(hash)
			s.observeCatchUpBlock(hash, blk.Number64().Uint64())
			// A one-shot insert is not enough: the proposal block's parent may
			// be a QC branch this node never applied. Chain-align exactly like
			// the local-hit path (walk back, switch with authority, replay).
			s.alignAndImport(blk, maxView)
		}(pid)
	}
}

// insertAuthorized imports consensus-requested blocks WITH branch-switch
// authority (the engine named this block/branch via a proposal, so reverting
// a losing applied sibling is legitimate). Falls back to the plain insert if
// the chain implementation doesn't support authorization.
func (s *Service) insertAuthorized(blocks []block.IBlock) (int, error) {
	defer s.enterImport()()
	if a, ok := s.cfg.chain.(interface {
		InsertChainAuthorized([]block.IBlock) (int, error)
	}); ok {
		return a.InsertChainAuthorized(blocks)
	}
	return s.cfg.chain.InsertChain(blocks)
}

// blockApplied reports whether the chain has EXECUTED the block onto the
// world state (it is on the applied lineage) — the evidence level a consensus
// vote needs. Body presence and a nil InsertChain error are NOT that
// evidence: a future-queued block returns nil from InsertChain, and a stored-
// but-never-executed block satisfies HasBlock (observed live: six validators
// voted a forked leader's inexecutable block into a CommitQC on exactly that
// confusion). Falls back to body presence for chain implementations without
// the applied-lineage query.
func (s *Service) blockApplied(hash types.Hash, number uint64) bool {
	if a, ok := s.cfg.chain.(interface {
		HasAppliedBlock(types.Hash, uint64) bool
	}); ok {
		return a.HasAppliedBlock(hash, number)
	}
	return s.cfg.chain.HasBlock(hash, number)
}

// BlockApplied exposes the applied-state probe to the consensus layer
// (hotstuff asserts for it on its BlockFetcher): the import-gated vote must
// be certified by executed state, not stored bytes.
func (s *Service) BlockApplied(hash types.Hash, number uint64) bool {
	return s.blockApplied(hash, number)
}

// notifyAppliedReplay reports the last block a chain-align replay applied when
// it stopped short of its target.
func (s *Service) notifyAppliedReplay(blk block.IBlock) {
	if n := s.importNotifier(); n != nil && s.blockApplied(blk.Hash(), blk.Number64().Uint64()) {
		n.NotifyBlockImported(blk.Hash(), blk.TxHash())
	}
}

// walkKey names a walk back that runs or waits.
type walkKey struct {
	hash    types.Hash
	maxView uint64
}

// alignStored is alignAndImport for a block this node has stored. These walks run
// one at a time, and one that waits holds no body.
func (s *Service) alignStored(hash types.Hash, maxView uint64) {
	key := walkKey{hash, maxView}
	if _, busy := s.storedWalks.LoadOrStore(key, struct{}{}); busy {
		return
	}
	defer s.storedWalks.Delete(key)
	s.storedWalk.Lock()
	defer s.storedWalk.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	if blk, _ := s.cfg.chain.GetBlockByHash(hash); blk != nil {
		s.alignAndImport(blk, maxView)
	}
}

// alignAndImport imports a consensus-requested block, aligning the applied
// branch SYNCHRONOUSLY along its parent chain in one pass: walk back through
// locally stored ancestors until one imports (its parent is applied — the
// authorized unwind reverts the losing sibling branch), then replay the
// descendants oldest-first, and finally notify the engine so the deferred
// import-gated vote fires. One pass, no async tug-of-war between candidates.
// Every "imported" decision below is judged by applied-state evidence, never
// by a nil insert error alone (future-queued blocks return nil too). maxView
// is the limit of the header view blk was fetched with.
func (s *Service) alignAndImport(blk block.IBlock, maxView uint64) {
	if blk == nil || s.rejectBadBlock(s.ctx, blk) {
		return
	}
	// Already applied: the walk-back + authorized replay is unnecessary (and
	// would re-enter the reorg path for a non-canonical sibling). Just notify
	// the engine. A block that is merely STORED falls through to the
	// walk-back — it still needs its ancestors executed.
	if s.blockApplied(blk.Hash(), blk.Number64().Uint64()) {
		if n := s.importNotifier(); n != nil {
			n.NotifyBlockImported(blk.Hash(), blk.TxHash())
		}
		s.profile1CheckImported(blk)
		return
	}
	cur := blk
	pending := []block.IBlock{} // without their bodies: they are read again for the replay
	for depth := 0; depth < 32; depth++ {
		if s.rejectBadBlock(s.ctx, cur) {
			return
		}
		certified := true
		if g := s.unnamed.Load(); g != nil {
			certified = g.nameParent(cur.Hash(), cur.ParentHash())
		}
		if s.syncOwnsHeight(cur.Number64().Uint64()) {
			// S5 Range: the sync importer owns this height and everything
			// below it; the walk-back would import it a second time.
			s.noteLiveSkip("fetch_on_miss", cur.Number64().Uint64(), cur.Hash())
			return
		}
		if _, err := s.insertAuthorized([]block.IBlock{cur}); err == nil &&
			s.blockApplied(cur.Hash(), cur.Number64().Uint64()) {
			break
		} else if errors.Is(err, consensus.ErrExecutionInvalid) {
			s.setBadBlock(s.ctx, cur.Hash())
			s.noteRefusedBranch(pending...)
			return
		}
		p, _ := s.cfg.chain.GetBlockByHash(cur.ParentHash())
		if p == nil || !certified && !s.blockApplied(p.Hash(), p.Number64().Uint64()) {
			// Genuinely missing ancestor: fetch it remotely; the current
			// blocks stay future-queued until it arrives and aligns. A
			// stored one that is not applied is walked to only when it is
			// certified, else it waits for its certificate the same way.
			// The closure holds no body.
			parent, limit := cur.ParentHash(), s.parentViewLimit(cur, maxView)
			s.withParent(cur, func() { s.fetchBlockByHash(parent, limit, nil) })
			return
		}
		pending = append(pending, block.NewBlock(cur.Header(), nil))
		cur = p
	}
	for i := len(pending) - 1; i >= 0; i-- {
		next := blk
		if i > 0 {
			if next, _ = s.cfg.chain.GetBlockByHash(pending[i].Hash()); next == nil {
				s.notifyAppliedReplay(cur) // gone meanwhile, as after an insert that fails
				return
			}
		}
		if _, err := s.insertAuthorized([]block.IBlock{next}); err != nil {
			// The replay ends on the block before: the engine must know it
			// as written, or it votes on no child of it.
			s.notifyAppliedReplay(cur)
			if errors.Is(err, consensus.ErrExecutionInvalid) {
				s.setBadBlock(s.ctx, pending[i].Hash())
				s.noteRefusedBranch(pending[:i]...)
			}
			log.Debug("fetch-on-miss: chain-align replay failed",
				"number", pending[i].Number64().Uint64(),
				"hash", pending[i].Hash().Hex()[:12], "err", err)
			return
		}
		if s.blockApplied(pending[i].Hash(), pending[i].Number64().Uint64()) {
			cur = pending[i]
		}
	}
	// The replay may have future-queued (rather than executed) the target —
	// e.g. its branch is inexecutable on this node's state. No evidence, no
	// notification: a vote must never certify a block this node hasn't run.
	if !s.blockApplied(blk.Hash(), blk.Number64().Uint64()) {
		log.Debug("fetch-on-miss: chain-align left the block unapplied; not notifying",
			"number", blk.Number64().Uint64(), "hash", blk.Hash().Hex()[:12])
		s.notifyAppliedReplay(cur)
		return
	}
	log.Info("fetch-on-miss: aligned and imported", "number", blk.Number64().Uint64(), "hash", blk.Hash().Hex()[:12], "walkback", len(pending))
	if n := s.importNotifier(); n != nil {
		n.NotifyBlockImported(blk.Hash(), blk.TxHash())
	}
	s.profile1CheckImported(blk)
	s.wakeUnnamed(blk.Hash())
}

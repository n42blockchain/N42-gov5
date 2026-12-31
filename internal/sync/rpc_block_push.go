// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"errors"
	gosync "sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/log"
)

// blockPushStreamHandler receives a block pushed directly by a HotStuff leader
// and imports it, so a follower can vote on / finalize the matching hash-only
// Proposal. This is the reliable alternative to single-publisher block gossip:
// when only the current leader publishes the block topic, the gossipsub mesh
// does not form and followers never receive the block. The leader therefore
// opens a direct stream to each peer and writes the block here (see
// p2p.RPCBlockPushTopicV1 and BlockChain.DirectPushBlock).
func (s *Service) blockPushStreamHandler(stream network.Stream) {
	defer func() { _ = stream.Close() }()

	// S32 (docs/QS_BLOCK_TIME_BUDGET.md 6di/6dj, N42_BLOCK_DECODE_REUSE_POOL):
	// a nil lookup (switch off, or no pool wired) makes decodeChunkedBlockReusePool
	// behave exactly like the plain decode; reused/decoded are then 0/0 and
	// carry no meaning (DecodeReuseStats' own zero-value caveat).
	var lookup block.TxLookup
	if BlockDecodeReusePoolOn() && s.cfg.txPool != nil {
		lookup = s.cfg.txPool.GetTx
	}
	// S31 (docs/QS_BLOCK_TIME_BUDGET.md 6dg/6dh): peek the header the instant
	// its own bytes are decoded, well before the (possibly 160k-transaction)
	// body below and before deferredCheck's own per-transaction walk. The
	// engine's HotStuff-2 extends-rule only ever needs the parent hash, a
	// header field -- this lets a two-phase Round 1 prepare vote fire on it
	// directly instead of waiting for the full deferred check. A peek
	// failure or a nil notifier is silently ignored; the ordinary decode and
	// deferredCheck below are completely unaffected either way.
	pid := stream.Conn().RemotePeer()
	notify := func(h *block.Header) {
		if n := s.importNotifier(); n != nil && h.Number != nil {
			n.NotifyBlockHeaderKnown(h.Hash(), h.ParentHash, h.Number.Uint64())
		}
	}
	var (
		blk *block.Block
		err error
	)
	if s.profile1Chain() {
		var charge *bodyCharge
		defer func() {
			if charge != nil {
				s.bodyDone(charge)
			}
		}()
		blk, err = s.readPushedBlock(stream, pid, &charge, notify, lookup)
	} else {
		leave, ok := s.pushReads.enter(pid, maxOtherBlocks)
		if !ok {
			log.Debug("block push: too many blocks of this peer are being read", "peer", pid)
			_ = stream.Reset()
			return
		}
		defer leave()
		blk, _, _, err = ReadChunkedBlockPeekHeader(stream, s.cfg.p2p, notify, lookup)
	}
	if err != nil {
		if errors.Is(err, errHeaderNotTaken) {
			log.Debug("block push: not taken", "peer", pid, "err", err)
		} else {
			log.Info("block push: read failed", "peer", pid, "err", err)
		}
		return
	}
	if s.rejectBadBlock(s.ctx, blk) {
		log.Debug("block push: dropping known bad branch", "number", blk.Number64().Uint64(), "hash", blk.Hash().Hex()[:12])
		return
	}
	s.observeCatchUpBlock(blk.Hash(), blk.Number64().Uint64())
	// Already stored (a re-pushed uncommitted leader block): skip re-entering
	// InsertChain's reorg path. Notify the engine only when the block is
	// actually APPLIED — a stored-but-never-executed body must not unlock an
	// import-gated vote (alignment is driven by the engine's per-proposal
	// fetch-on-miss, not by every re-push, to avoid unwind storms).
	if s.cfg.chain.HasBlock(blk.Hash(), blk.Number64().Uint64()) {
		if n := s.importNotifier(); n != nil && s.blockApplied(blk.Hash(), blk.Number64().Uint64()) {
			n.NotifyBlockImported(blk.Hash(), blk.TxHash())
		}
		s.profile1CheckImported(blk)
		return
	}
	s.handlePushedBlock(blk, DeferredCheckConcurrentOn())
}

// readPushedBlock reads a pushed block on profile 1. The header is judged before
// more than the start of the body is read; a block that isn't taken resets the
// stream, so that its sender doesn't go on. The
// charge for the body is set before the body is read; the caller ends it.
func (s *Service) readPushedBlock(stream network.Stream, pid peer.ID, charge **bodyCharge, notify func(*block.Header), lookup block.TxLookup) (*block.Block, error) {
	leave, ok := s.pushReads.enter(pid, maxPushReads)
	if !ok {
		_ = stream.Reset()
		return nil, errors.Join(errHeaderNotTaken, errors.New("too many blocks of this peer are being read"))
	}
	defer func() { leave() }() // the import doesn't count
	var (
		header  *block.Header
		lane    blockLane
		release = func() {}
	)
	defer func() { release() }()
	blk, _, _, err := readFirstChunkedBlock(stream, s.cfg.p2p, chunkHooks{head: func(head []byte, total uint64) error {
		h, err := peekHeadOfBlock(head, total)
		if err != nil {
			return s.pushRefused(pid, rejected(err))
		}
		place, taken, err := s.pushedHeaderCheck(s.ctx, pid, h, total)
		if err != nil {
			return err
		}
		*charge = taken
		leaveRead := leave
		leave = func() { place.leave(); leaveRead() }
		header, lane = h, place.key.lane
		SetStreamReadDeadline(stream, respTimeout) // the check may have waited
		return nil
	}, body: func() error {
		done, ok := s.bodyWork.enter(s.ctx, bodyTurn{current: s.currentBody(header), leader: lane == laneLeader, member: s.ListedMember(pid)})
		if !ok {
			return s.ctx.Err()
		}
		release = done
		return nil
	}}, lookup)
	if c, ok := s.cfg.chain.(blockBodyChecker); ok && err == nil && !s.cfg.chain.HasBlock(blk.Hash(), blk.Number64().Uint64()) {
		_ = c.CheckBlockBody(blk) // the root stays with blk; the body is judged later
	}
	release()
	if err != nil {
		_ = stream.Reset()
		if c := *charge; c != nil {
			*charge = nil
			s.bodyDone(c)
			s.noteGaveWay(pid, c.hash, true)
		}
		return nil, err
	}
	// The engine may be busy: it is told when the stream has been read, and the
	// place of the peer is free.
	leave()
	leave = func() {}
	notify(header)
	return blk, nil
}

// maxPushReads is how many pushed blocks of one peer are read at one time on
// profile 1, those above the places of a lane up to their header, so that their
// hash is known.
const maxPushReads = 8

// maxOtherBlocks is, on other chains, how many pushed blocks of one peer are read
// and imported, and how many blocks are sent to one peer by hash, at one time.
const maxOtherBlocks = 16

// pushReads counts blocks in work, by peer.
type pushReads struct {
	mu gosync.Mutex
	by map[peer.ID]int
}

func (p *pushReads) enter(pid peer.ID, most int) (done func(), ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.by[pid] >= most {
		return nil, false
	}
	if p.by == nil {
		p.by = make(map[peer.ID]int)
	}
	p.by[pid]++
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.by[pid]--; p.by[pid] <= 0 {
			delete(p.by, pid)
		}
	}, true
}

// handlePushedBlock runs the deferred-execution check and InsertChain on a
// freshly-decoded, not-yet-stored pushed block. Factored out of
// blockPushStreamHandler (S42) so this ordering logic is testable without a
// live network.Stream; concurrent is DeferredCheckConcurrentOn() read once
// by the caller and passed in explicitly (not read again here), so a test
// can drive both orderings without the env-backed switch's own sync.Once
// memoizing a single value for the whole test binary -- the same pattern
// S32's decodeChunkedBlockReusePool already established (lookup passed in,
// not read from BlockDecodeReusePoolOn() internally).
func (s *Service) handlePushedBlock(blk *block.Block, concurrent bool) {
	if !s.unaskedViewOK("push", blk) {
		return
	}
	if s.syncOwnsHeight(blk.Number64().Uint64()) {
		// S5 Range: the sync importer owns this height (no check, no vote).
		s.noteLiveSkip("push", blk.Number64().Uint64(), blk.Hash())
		return
	}
	if s.holdUnnamed("push", blk) {
		return
	}
	s.importPushed(blk, concurrent)
}

// importPushed checks and imports a block that may be executed now.
func (s *Service) importPushed(blk *block.Block, concurrent bool) {
	s.pushInflight.Store(blk.Hash(), struct{}{})
	defer s.pushInflight.Delete(blk.Hash())
	log.Info("block push: arrived", "number", blk.Number64().Uint64(), "txs", len(blk.Transactions()), "tMs", time.Now().UnixMilli())
	// S42 (docs/QS_BLOCK_TIME_BUDGET.md 6dx/6dy, N42_DEFERRED_CHECK_CONCURRENT):
	// today's order runs CheckDeferredBlock (228ms median WORK, 6dx) to
	// completion before InsertChain even starts. The check does not gate
	// InsertChain -- it never returns a plan, a sender list or anything else
	// InsertChain reads (PART 1); InsertChain's own executor independently
	// re-validates nonces/balances/gas via real EVM execution, so a block
	// that fails the check fails execution too (the one exception: blob
	// transactions, which the check rejects outright but the executor would
	// process normally -- see 6dy). With the switch on, InsertChain is
	// dispatched immediately and the check runs concurrently on its own
	// goroutine; deferredCheck already tolerates running on an arbitrary
	// goroutine (retryDeferredChildren already calls it from a
	// time.AfterFunc callback) and already avoids bc.lock/the pool lock
	// (its own reads use bc.qmdbRootComputer.LockReaders() and a fresh
	// read-tx). Whichever finishes first advances the vote gate through the
	// EXISTING notification paths -- deferredAttested's own callers already
	// accept importedBlocks OR deferredAttested, so "imported first" and
	// "checked first" are both already-handled orderings; no consensus-side
	// change is needed. A check failure after InsertChain has already
	// succeeded changes nothing: deferredCheck never votes on failure (it
	// only calls NotifyBlockChecked on success), so the only possible
	// effect of a losing, failing check is the log line below -- the
	// import's own outcome, and the vote already unlocked by
	// NotifyBlockImported, are both untouched.
	if concurrent {
		go s.deferredCheck(blk)
	} else {
		s.deferredCheck(blk)
	}
	// S39 (docs/QS_BLOCK_TIME_BUDGET.md 6dr/6ds): the instant this block is
	// handed to InsertChain -- the near side of whatever lock/queue wait
	// sits between here and insertChain's own per-block processing start
	// (SetInsertStartTMs, internal's insertChain loop); the gap between the
	// two IS that wait, named by having both points rather than a separate
	// duration field. insDispatchTMs (S42) is the same instant, kept
	// separately so it can be compared against chkStart/chkEnd without
	// relying on qTMs' own, earlier-established meaning.
	if contentionDiagEnabled {
		now := timeNowMs()
		blk.SetQueueTMs(now)
		blk.SetInsDispatchTMs(now)
	}
	if orphan, err := s.insertOne(blk); err != nil || orphan {
		if orphan {
			if s.leaveUnfinished(blk) {
				return
			}
			// Missing parent (e.g. a committed same-height sibling this node
			// never received): queue the child and actively fetch the parent
			// by hash — mirroring the gossip path — instead of dropping it.
			log.Debug("block push: parent missing, queuing + fetching parent",
				"number", blk.Number64().Uint64(), "parent", blk.ParentHash().Hex()[:12])
			_ = s.cfg.chain.AddFutureBlock(blk)
			s.fetchMissingParent(blk)
			return
		}
		if errors.Is(err, consensus.ErrExecutionInvalid) {
			s.setBadBlock(s.ctx, blk.Hash())
		}
		log.Info("block push: insert failed", "number", blk.Number64().Uint64(), "err", err)
		return
	}
	log.Info("block push: received", "number", blk.Number64().Uint64(), "hash", blk.Hash().Hex()[:12], "tMs", time.Now().UnixMilli())
	// Notify the HotStuff engine that this block is imported so a deferred
	// import-gated prepare vote can be cast. The gossip path does this in
	// subscriber_blocks.go; the direct-push path must do it too, otherwise a
	// pushed block never triggers EventBlockImported and the round stalls.
	// A nil insert error is not proof of execution (future-queued blocks
	// return nil too) — require applied-state evidence.
	if n := s.importNotifier(); n != nil && s.blockApplied(blk.Hash(), blk.Number64().Uint64()) {
		n.NotifyBlockImported(blk.Hash(), blk.TxHash())
	}
	s.profile1CheckImported(blk)
	s.retryDeferredChildren(blk.Hash())
}

func (s *Service) forgetDeferredAttempts(hash types.Hash) {
	s.deferredMu.Lock()
	delete(s.deferredAttempts, hash)
	s.deferredMu.Unlock()
}

// deferredCheck runs the deferred-execution vote check on an arrived block
// and tells the consensus layer when it passes; a block whose parent is not
// applied yet is kept and checked again when the parent lands.
func (s *Service) deferredCheck(blk block.IBlock) {
	checker, ok := s.cfg.chain.(DeferredBlockChecker)
	if !ok || s.importNotifier() == nil {
		return
	}
	if s.syncOwnsHeight(blk.Number64().Uint64()) {
		// S5 Range: a passing check could unlock a vote on a height this
		// node has not imported; the sync importer owns it.
		s.noteLiveSkip("deferred_check", blk.Number64().Uint64(), blk.Hash())
		s.forgetDeferredAttempts(blk.Hash())
		return
	}
	// S39 (docs/QS_BLOCK_TIME_BUDGET.md 6dr/6ds): brackets CheckDeferredBlock's
	// own call. A block whose parent is not yet applied re-enters this
	// function via retryDeferredChildren; the LATEST attempt's stamps are
	// what SetCheckStamps keeps, matching "the deferred check that actually
	// ran" rather than the first, retried attempt.
	var tChkStart int64
	if contentionDiagEnabled {
		tChkStart = timeNowMs()
	}
	checked, retry, err := checker.CheckDeferredBlock(blk)
	if contentionDiagEnabled {
		if b, ok := blk.(interface{ SetCheckStamps(int64, int64) }); ok {
			b.SetCheckStamps(tChkStart, timeNowMs())
		}
	}
	if !checked || err == nil || !retry { // it does not come back by the timer
		s.forgetDeferredAttempts(blk.Hash())
	}
	if !checked {
		return
	}
	if s.profile1Chain() && (err == nil || !retry) {
		if errors.Is(err, hotstuff.ErrProfile1TimeFuture) {
			s.profile1TooEarly(blk)
		} else {
			s.p1Verdicts.put(blk.Hash(), err == nil)
		}
	}
	if err == nil {
		log.Info("deferred check: block passes, vote may proceed before its import", "number", blk.Number64().Uint64(), "hash", blk.Hash().Hex()[:12], "tMs", time.Now().UnixMilli())
		s.importNotifier().NotifyBlockChecked(blk.Hash(), blk.ParentHash())
		return
	}
	if retry {
		parent := blk.ParentHash()
		s.deferredMu.Lock()
		if s.deferredPending == nil {
			s.deferredPending = make(map[types.Hash][]block.IBlock)
			s.deferredAttempts = make(map[types.Hash]int)
		}
		s.deferredAttempts[blk.Hash()]++
		if s.deferredAttempts[blk.Hash()] > deferredMaxAttempts || len(s.deferredPending) > deferredMaxPendingParents {
			// Give up: the old import-gated vote still applies once the
			// block imports; nothing is lost but the pipeline's head start.
			delete(s.deferredAttempts, blk.Hash())
			s.deferredMu.Unlock()
			if errors.Is(err, consensus.ErrInternal) { // this node cannot read its own data
				log.Warn("deferred check: a local error kept this node from checking the block, no vote before its import", "number", blk.Number64().Uint64(), "hash", blk.Hash().Hex()[:12], "err", err)
			} else {
				log.Debug("deferred check: giving up the pre-import vote for this block", "number", blk.Number64().Uint64(), "err", err)
			}
			return
		}
		s.deferredPending[parent] = append(s.deferredPending[parent], blk)
		s.deferredMu.Unlock()
		log.Debug("deferred check: waiting for the parent to apply", "number", blk.Number64().Uint64(), "err", err)
		// The parent may have applied between the check and the enqueue,
		// or may land through a path that does not call
		// retryDeferredChildren (a fetch, the future queue, the miner's own
		// write): poll it back on a short timer.
		time.AfterFunc(deferredRetryInterval, func() { s.retryDeferredChildren(parent) })
		return
	}
	log.Warn("deferred check FAILED: not voting for this block", "number", blk.Number64().Uint64(), "hash", blk.Hash().Hex()[:12], "err", err)
}

// retryDeferredChildren re-runs the deferred check of the blocks waiting on
// parent, after parent was imported.
func (s *Service) retryDeferredChildren(parent types.Hash) {
	s.deferredMu.Lock()
	children := s.deferredPending[parent]
	delete(s.deferredPending, parent)
	s.deferredMu.Unlock()
	for _, c := range children {
		s.deferredCheck(c)
	}
	s.wakeUnnamed(parent)
}

const (
	deferredRetryInterval     = 200 * time.Millisecond
	deferredMaxAttempts       = 60 // ~12 s of polling a parent that never applies here
	deferredMaxPendingParents = 64
)

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Top-level HotStuff service: pub/sub wiring and libp2p transport.
// Owns the libp2p pubsub handle, peer identity, crypto primitives and
// the main event loop that fans consensus messages to the engine.
// Serialises output via a sync.Mutex and handles peer connection
// lifecycles so the engine sees a stable validator view.

package hotstuff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/synclegacy"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// P2PPublisher abstracts the P2P layer for broadcasting and subscribing.
type P2PPublisher interface {
	PublishToTopic(ctx context.Context, topic string, data []byte, opts ...pubsub.PubOpt) error
	SubscribeToTopic(topic string, opts ...pubsub.SubOpt) (*pubsub.Subscription, error)
	Encoding() encoder.NetworkEncoding
}

// P2PDirectSender extends P2PPublisher with direct peer-to-peer stream messaging.
// Implemented by the full p2p.Service when available.
type P2PDirectSender interface {
	P2PPublisher
	// SendRawBytes sends raw bytes to a specific peer via a libp2p stream protocol.
	SendRawBytes(ctx context.Context, data []byte, topic string, pid peer.ID) error
	// SetStreamHandler registers a handler for inbound stream protocol messages.
	SetStreamHandler(topic string, handler func(data []byte, from peer.ID))
	// ConnectedPeers returns all currently connected peer IDs.
	ConnectedPeers() []peer.ID
}

// BlockProducer abstracts the miner for leader block production.
type BlockProducer interface {
	// TriggerBlockProduction starts building a block for the current view.
	// parentHash, when non-zero, is the block the proposal MUST extend — the
	// HighQC/LockedQC block per HotStuff-2's safety rule. Building on the
	// local head instead makes each leader extend ITS OWN uncommitted
	// same-height candidate, forcing a branch switch on every node each view,
	// oscillating the network so a quorum never forms. Zero = local head
	// (genesis / no lock).
	TriggerBlockProduction(parentHash types.Hash)
	// CommitToCanonical forces the HotStuff-committed block to be the canonical
	// head, so every node's chain follows the single committed chain rather than
	// the candidate each node happened to insert locally.
	CommitToCanonical(hash types.Hash) error
}

// LeaderBuildFailureSource is the optional extension of BlockProducer that
// reports a leader build abandoned because its parent stopped being the
// applied head mid-build (a passive import applied a block on top of it).
// The service then re-runs the leader gate on the same parent and builds
// again while the view still allows a proposal.
type LeaderBuildFailureSource interface {
	SetLeaderBuildFailedHook(fn func(parent types.Hash, err error))
}

// CanonicalCommitterWithTx is the optional extension of BlockProducer that
// exposes the canonicalization transaction, so the consensus state can be
// persisted in the SAME transaction instead of one of its own. Probed by type
// assertion like SpeculativeBlockProducer, so a producer without it simply
// keeps the two-transaction path.
//
// Why it exists: a profile at the 480M tier put mdbx_txn_begin for WRITE
// transactions at 20.4% of all node CPU -- more than the page writes
// themselves. MDBX has one writer and charges txn_begin in proportion to
// freelist pressure, so a second write transaction per committed block costs
// far more than the 415 bytes it carries.
type CanonicalCommitterWithTx interface {
	CommitToCanonicalWith(hash types.Hash, inTx func(kv.RwTx) error) error
}

// SpeculativeBlockProducer is the optional extension of BlockProducer for
// cross-view speculative building: build (but do not seal or propose) a block
// extending parentHash, to be collected by the next TriggerBlockProduction if
// the parent matches. Implemented by the miner; probed by type assertion so
// simpler producers keep working.
type SpeculativeBlockProducer interface {
	PrepareSpeculativeBlock(parentHash types.Hash)
}

// BlockFetcher fetches a proposed block by hash when it isn't already local
// (fetch-on-miss), and catches a lagging/forked node up to the converged chain
// by range (CatchUp). Implemented by the sync layer.
type BlockFetcher interface {
	FetchBlockByHash(hash types.Hash)
	CatchUp()
	// HeightBehind reports how many blocks the local head trails the best peer
	// (0 when synced, ahead, or when no peer height is known yet). Used as the
	// block-production sync-gate: a far-behind validator that produces a block
	// builds on a stale head and self-forks, spawning a rogue candidate that can
	// propagate and destabilize the network.
	HeightBehind() uint64
}

// proposedBlockFetcher fetches the block that a proposal of view names; a
// block with a header view above it is not stored (rule 5e).
type proposedBlockFetcher interface {
	FetchProposedBlock(hash types.Hash, view uint64)
}

// blockProductionSyncGate is the height lag (in blocks) above which a leader
// pauses block production and catches up first. A small allowance absorbs the
// transient one-block lag of normal operation (a leader that just committed a
// height its peers already have) without halting production, while still
// catching the startup self-fork case where a node trails by many blocks.
const blockProductionSyncGate = 2

// committedUnexecutedRetryLimit is the number of consecutive local execution
// checks that may fail before leaders refuse to extend an unavailable parent.
// The streak deliberately spans distinct commit hashes: a lagging node sees a
// new CommitQC every view, so resetting on hash change would keep the guard at
// one forever. A short grace period still covers normal block-arrival skew.
const committedUnexecutedRetryLimit = 3

// heightBehind returns how far the local head trails the network, or 0 when no
// block fetcher is wired (preserving unconditional production for chains without
// the sync layer).
//
// A fetcher that offers HeightBehindQuorum gets f+1 of the current validator
// set: it then reports only a gap proven by a verified CommitQC or advertised
// by at least f+1 distinct peers, so a single peer lying in its Status
// message cannot stop this leader from producing (sync review S0a / C2).
func (s *Service) heightBehind() uint64 {
	if s.blockFetcher == nil {
		return 0
	}
	if q, ok := s.blockFetcher.(interface{ HeightBehindQuorum(int) uint64 }); ok {
		return q.HeightBehindQuorum(s.claimQuorum())
	}
	return s.blockFetcher.HeightBehind()
}

// syncProductionPaused reports whether the sync layer is in Range mode (S5,
// N42_SYNC_PIPELINE=1): the node is catching up and its sync importer owns
// the heights below the range end, so a leader must not produce. A fetcher
// without the probe (or with the pipeline off) never pauses production.
func (s *Service) syncProductionPaused() bool {
	if s.blockFetcher == nil {
		return false
	}
	p, ok := s.blockFetcher.(interface{ SyncProductionPaused() bool })
	return ok && p.SyncProductionPaused()
}

// claimQuorum is the number of distinct peers whose advertised heights must
// agree before a claimed gap stops production: f+1, so at least one of them
// is honest. Without a known validator set it degrades to 1.
func (s *Service) claimQuorum() int {
	if s.engine == nil {
		return 1
	}
	ce := s.engine.Engine()
	if ce == nil {
		return 1
	}
	vs := ce.CurrentValidatorSet()
	if vs == nil || vs.IsEmpty() {
		return 1
	}
	return int(vs.FaultTolerance()) + 1
}

// blockExecutionStatus checks the applied-lineage evidence exposed by the sync
// layer. The bool result is false only when the probe is unavailable; a missing
// local header is a checked, unexecuted result.
func (s *Service) blockExecutionStatus(hash types.Hash) (applied, checked bool, number uint64) {
	probe, ok := s.blockFetcher.(interface {
		BlockApplied(types.Hash, uint64) bool
	})
	if !ok {
		return false, false, 0
	}
	if s.db == nil {
		return false, true, 0
	}
	haveHeader := false
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		if hdr, err := rawdb.ReadHeaderByHash(tx, hash); err == nil && hdr != nil && hdr.Number != nil {
			number = hdr.Number.Uint64()
			haveHeader = true
		}
		return nil
	})
	if !haveHeader {
		return false, true, 0
	}
	return probe.BlockApplied(hash, number), true, number
}

// observeCommittedExecution records high-visibility evidence that a committed
// block has not executed locally. countMetric is true only for the CommitQC
// event; retry observations update the consecutive-failure guard without
// inflating the event counter.
func (s *Service) observeCommittedExecution(hash types.Hash, countMetric bool) (bool, uint8, uint64) {
	applied, checked, number := s.blockExecutionStatus(hash)
	if !checked {
		return true, 0, number // compatibility for deployments without the applied probe
	}
	s.pendingMu.Lock()
	if applied {
		s.unexecutedCommitHash = types.Hash{}
		s.unexecutedCommitFailures = 0
		s.pendingMu.Unlock()
		return true, 0, number
	}
	// Do not reset the streak when the commit hash changes. A node whose
	// execution head is falling behind observes a different missing committed
	// block every view; per-hash counting never reaches the production gate.
	s.unexecutedCommitHash = hash
	if s.unexecutedCommitFailures < ^uint8(0) {
		s.unexecutedCommitFailures++
	}
	failures := s.unexecutedCommitFailures
	s.pendingMu.Unlock()

	if countMetric {
		metricCommittedUnexecuted.Inc()
	}
	// Benign during catch-up: the commit can arrive before the block, which
	// is then imported. The metric counts every occurrence; a persistent
	// streak is acted on by the caller's production gate.
	log.Warn("hotstuff: committed block not executed locally",
		"hash", hash, "number", number, "failures", failures)
	return false, failures, number
}

// requestCommittedCatchUp uses the CommitQC-authenticated block number as a
// catch-up target. Peer status heights are refreshed much less frequently than
// HotStuff commits, so relying only on advertised height can leave a restarted
// validator permanently chasing a stale target.
func (s *Service) requestCommittedCatchUp(hash types.Hash, number uint64) {
	s.requestCatchUp(hash, number, true)
}

// requestCatchUp takes committed false for the block a leader builds on: a quorum
// certificate names it, not always a CommitQC.
func (s *Service) requestCatchUp(hash types.Hash, number uint64, committed bool) {
	if s.blockFetcher == nil {
		return
	}
	targeted, hasTargetedCatchUp := s.blockFetcher.(interface{ CatchUpTo(uint64) })
	if hasTargetedCatchUp && number > 0 {
		go targeted.CatchUpTo(number)
		return
	}
	if byHash, ok := s.blockFetcher.(interface{ CatchUpToHash(types.Hash) }); ok && committed {
		byHash.CatchUpToHash(hash)
		return
	}
	if toParent, ok := s.blockFetcher.(interface{ CatchUpToParent(types.Hash) }); ok && !committed {
		toParent.CatchUpToParent(hash)
		return
	}
	s.blockFetcher.FetchBlockByHash(hash)
	if !hasTargetedCatchUp {
		return
	}

	// The CommitQC can beat the block body to this node, so the first probe has
	// no header number. Fetch the authenticated hash, then briefly wait for its
	// header to land and convert it into a range target. Without this bridge a
	// restarted node falls back to one-parent-at-a-time fetches and cannot catch
	// a chain that is producing faster than that retry loop.
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-deadline.C:
				return
			case <-ticker.C:
				_, checked, observedNumber := s.blockExecutionStatus(hash)
				if checked && observedNumber > 0 {
					targeted.CatchUpTo(observedNumber)
					return
				}
			}
		}
	}()
}

// committedParentBlocked rechecks the proposed consensus parent and fails
// closed after repeated local execution failures. The failure streak is
// chain-wide rather than keyed by hash because commits keep advancing while a
// restarted node's execution head is stalled.
func (s *Service) committedParentBlocked(parentHash types.Hash) bool {
	s.pendingMu.Lock()
	hasExecutionGap := s.unexecutedCommitFailures > 0 && parentHash != (types.Hash{})
	s.pendingMu.Unlock()
	if !hasExecutionGap {
		return false
	}
	applied, failures, number := s.observeCommittedExecution(parentHash, false)
	if applied || failures < committedUnexecutedRetryLimit {
		return false
	}
	s.requestCatchUp(parentHash, number, false)
	log.Error("hotstuff: refusing block production on unexecuted committed parent",
		"hash", parentHash, "number", number, "failures", failures)
	return true
}

// ensureParentApplied guarantees the block a leader is about to extend is the
// live applied head, and re-applies it when the applied head trails it.
//
// Two recovery paths run at startup and they can disagree. The execution layer
// reverts speculative (uncommitted) blocks back to the last COMMITTED head
// (BlockChain.revertSpeculativeOnStartup); consensus restores its LockedQC from
// disk, and that lock may name exactly the uncommitted block the revert just
// rolled back. Every leader then extends the locked block,
// checkQMDBLeaderSealParent finds a parent that is no longer the applied head,
// and the sealed block is dropped as ErrStaleSeal. Nothing is broadcast, the
// view times out, the next leader repeats it — the fleet wedges while the
// loudest symptom is an Info line saying a seal lost to a competing candidate.
//
// Observed live 2026-08-21: seven validators stopped together at applied
// 14527898 / committed 14527897 and then spun through 13 views producing
// nothing. A single restarting node self-heals (its peers keep committing and
// catch-up re-imports the block); it is the fleet-wide restart, where nobody
// can make progress, that needs this.
//
// Re-applying goes through the sync layer's fetch-on-miss, which already knows
// how to walk back to an applied ancestor and replay forward, and fetches the
// body from a peer when this node lacks it. That is asynchronous; a completed
// import wakes the output loop to retry if the same leader view is still valid.
//
// Returns true when production may proceed.
func (s *Service) ensureParentApplied(parentHash types.Hash) bool {
	if parentHash == (types.Hash{}) || s.db == nil || s.blockFetcher == nil {
		return true
	}
	var (
		appliedNum  uint64
		appliedHash types.Hash
		haveApplied bool
		parentNum   uint64
		haveParent  bool
		minerCan    bool
	)
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		// Read the SAME marker checkQMDBLeaderSealParent rejects against, so
		// this gate and the failure it prevents cannot drift apart.
		if n, h, ok, rerr := rawdb.ReadQMDBApplied(tx); rerr == nil && ok {
			appliedNum, appliedHash, haveApplied = n, types.Hash(h), true
		}
		hdr, rerr := rawdb.ReadHeaderByHash(tx, parentHash)
		if rerr != nil || hdr == nil || hdr.Number == nil {
			return nil
		}
		parentNum, haveParent = hdr.Number.Uint64(), true
		if !haveApplied || appliedNum < parentNum {
			return nil
		}
		// The applied head is not behind the parent. The miner's align
		// handles it when the parent is on the applied lineage (it unwinds
		// the descendants) or is a sibling it can import itself: body stored
		// and the parent's own parent on the applied lineage, so one
		// authorized import switches the branch. Compared by hash at the
		// parent's height, never by height alone: a deeper sibling branch,
		// or a parent whose body is missing, the miner cannot recover — it
		// neither fetches nor walks back — and needs the re-apply below.
		if onAppliedLineage(tx, parentHash, parentNum, appliedNum, appliedHash) {
			minerCan = true
			return nil
		}
		minerCan = parentNum > 0 && len(rawdb.ReadStorageBodyRAW(tx, parentHash, parentNum)) > 0 &&
			onAppliedLineage(tx, hdr.ParentHash, parentNum-1, appliedNum, appliedHash)
		return nil
	}); err != nil {
		return true // never block production on a failed diagnostic read
	}
	// No marker means no speculative-apply tracking (non-QMDB commitment), and
	// then there is no stale-seal rejection to pre-empt either.
	if !haveApplied || appliedHash == parentHash {
		return true
	}
	// "Applied trails the lock" is always ours (replaying forward is what the
	// miner cannot do). An ordinary one-deep branch switch is the miner's.
	if minerCan {
		return true
	}
	log.Warn("hotstuff: consensus parent is not the applied head; re-applying before producing",
		"parent", parentHash, "parentNumber", parentNum, "haveParentHeader", haveParent,
		"appliedNumber", appliedNum, "appliedHash", appliedHash)
	metricParentReapplied.Inc()
	s.blockFetcher.FetchBlockByHash(parentHash)
	return false
}

// triggerBlockProduction runs three gates before handing the build to the miner.
// Each is timed: the leader's ViewStart -> ProposalSent stage measures 615 ms
// under load while the miner's own phase timers account for only ~262 ms of it,
// so the missing time is either in these gates (ensureParentApplied opens a read
// transaction on every view) or in the wait for the single worker goroutine,
// which "miner: work queue wait" reports from the other side. Observability
// only -- no gate is skipped or reordered.
func (s *Service) triggerBlockProduction(view ViewNumber, parentHash types.Hash) {
	if s.silenced() {
		log.Warn("hotstuff: not producing, node halted", "view", uint64(view))
		return
	}
	// Profile 1: a member that may not vote in view builds nothing for it.
	// AM50 (every chain): nor does a node whose lock or committed QC is
	// kept unverified at restore, or whose restore latch is set.
	if ce := s.consensusEngine(); ce != nil {
		if reason := ce.ProductionRefused(view); reason != "" {
			s.pendingProduction = nil
			noteProductionRefused(view, reason, "trigger")
			return
		}
		if reason := ce.RestoreProductionRefused(); reason != "" {
			s.pendingProduction = nil
			noteRestoreProductionRefused(view, reason, "trigger")
			return
		}
	}
	base := s.buildBase(view, parentHash)
	s.pendingProduction = &productionRequest{view: view, parent: parentHash, base: base}
	tGate := time.Now()
	var dBehind, dCommitted, dApplied time.Duration
	logGates := func(outcome string) {
		log.Info("hotstuff: leader gate phases", "view", uint64(view), "outcome", outcome,
			"behindNs", dBehind.Nanoseconds(), "committedNs", dCommitted.Nanoseconds(),
			"appliedNs", dApplied.Nanoseconds(), "totalNs", time.Since(tGate).Nanoseconds())
	}
	if s.syncProductionPaused() {
		dBehind = time.Since(tGate)
		logGates("sync-range")
		log.Warn("hotstuff: sync is in Range mode, skipping block production", "view", view)
		return
	}
	if behind := s.heightBehind(); behind > blockProductionSyncGate {
		dBehind = time.Since(tGate)
		logGates("behind")
		log.Warn("hotstuff: behind peers, skipping block production and catching up",
			"view", view, "behind", behind, "gate", blockProductionSyncGate)
		if s.blockFetcher != nil {
			go s.blockFetcher.CatchUp()
		}
		// AM42: give the view up now rather than sit it out under back-off;
		// the TC moves the fleet on while this node catches up.
		if ce := s.engine.Engine(); ce != nil {
			go func() {
				if err := ce.TimeoutViewNow(view); err != nil {
					log.Warn("hotstuff: behind-leader timeout failed", "view", view, "err", err)
				}
			}()
		}
		return
	}
	dBehind = time.Since(tGate)
	// Behind the gates above: a leader that is behind asks for catch-up and gives
	// the view up also when its parent is passed.
	if s.parentPassed(view, parentHash, base) {
		s.pendingProduction = nil
		s.lastTrigger = &productionRequest{view: view, parent: parentHash, base: base} // keeps the base
		return
	}
	tC := time.Now()
	if s.committedParentBlocked(parentHash) {
		dCommitted = time.Since(tC)
		logGates("committed-parent-blocked")
		// The guard fires on a chain-wide streak of commits that landed
		// before their block was executed here -- routine at 163k a block,
		// where the commit QC outruns the follower's 1.5 s import -- and the
		// parent is then one import away: round 35ze B1, both timeouts were
		// this gate at a tenure handoff, the parent applied 100 ms later, and
		// nothing resumed the view because only the parent-not-applied
		// branch registered a retry. Register it here too.
		return
	}
	dCommitted = time.Since(tC)
	tA := time.Now()
	if !s.ensureParentApplied(parentHash) {
		dApplied = time.Since(tA)
		logGates("parent-not-applied")
		return
	}
	dApplied = time.Since(tA)
	logGates("trigger")
	s.pendingProduction = nil
	if lt := s.lastTrigger; lt == nil || lt.view != view || lt.parent != parentHash {
		s.lastTrigger = &productionRequest{view: view, parent: parentHash, base: base}
	}
	s.blockProducer.TriggerBlockProduction(parentHash)
}

// buildBase is the committed head when a build on parent was first asked for in
// view.
func (s *Service) buildBase(view ViewNumber, parent types.Hash) (base rawdb.CommittedBase) {
	for _, req := range []*productionRequest{s.pendingProduction, s.lastTrigger} {
		if req.is(view, parent) {
			return req.base
		}
	}
	if s.db != nil {
		_ = s.db.View(s.ctx, func(tx kv.Tx) error { base = rawdb.ReadCommittedBase(tx); return nil })
	}
	return base
}

// parentPassed reports whether the committed chain passed parent, so that no
// build on it is of use, and logs by which block.
func (s *Service) parentPassed(view ViewNumber, parent types.Hash, base rawdb.CommittedBase) (passed bool) {
	if parent == (types.Hash{}) || s.db == nil {
		return false
	}
	var by rawdb.PassedBy
	var byView uint64
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		if by, passed = rawdb.ReadParentPassed(tx, parent, base); passed {
			if h := rawdb.ReadHeader(tx, by.Hash, by.Number); h != nil {
				byView, _ = ExtractViewFromExtra(h.Extra)
			}
		}
		return nil
	})
	if passed {
		metricLeaderBuildPassed.Inc()
		// A parent beside the committed block with parentCertView above
		// committedView can mean a conflict; below it is the ordinary case.
		log.Info("hotstuff: no leader build, a committed block passed its parent", "view", uint64(view), "parent", parent,
			"parentCertView", uint64(s.lockViewOf(parent)),
			"committedHeight", by.Number, "committedBlock", by.Hash, "committedView", byView)
	}
	return passed
}

// lockViewOf is the view of the lock's certificate if the lock names block, else 0.
func (s *Service) lockViewOf(block types.Hash) ViewNumber {
	ce := s.consensusEngine()
	if ce == nil {
		return 0
	}
	ce.mu.Lock()
	defer ce.mu.Unlock()
	if qc := ce.roundState.LockedQC(); qc.BlockHash == block {
		return qc.View
	}
	return 0
}

// leaderBuildRetryBackoff spaces the re-runs of a leader build lost to a
// passive apply, so a burst of late imports cannot spin the worker.
var leaderBuildRetryBackoff = 200 * time.Millisecond

// noteLeaderBuildFailed is the miner's hook (worker goroutine): a leader build
// on parent was abandoned because the parent is no longer the applied head.
// It only schedules a wakeup; the output loop decides.
func (s *Service) noteLeaderBuildFailed(parent types.Hash, err error) {
	log.Warn("hotstuff: leader build lost its parent as the applied head; scheduling a rebuild",
		"parent", parent.Hex()[:12], "err", err, "tMs", time.Now().UnixMilli())
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		t := time.NewTimer(leaderBuildRetryBackoff)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		select {
		case s.leaderBuildRetry <- parent:
		default:
		}
	}()
}

// retryLeaderBuild runs only on the output loop. It re-runs the leader gate
// and the build for the view that triggered the lost build, on exactly the
// parent that trigger used (the highQC block; AM38 -- never re-chosen here),
// as long as that block is still the lock's, and this member still leads that
// view, has not proposed in it and may still produce (ProductionRefused: no own
// Timeout, entry journalled, not abstaining). The view's own timeout is the
// deadline.
func (s *Service) retryLeaderBuild(parent types.Hash) {
	req := s.lastTrigger
	if req == nil || req.parent != parent || s.blockProducer == nil {
		return
	}
	ce := s.consensusEngine()
	if ce == nil {
		return
	}
	ce.mu.Lock()
	ok := !ce.removed && ce.isMember() && ce.roundState.CurrentView() == req.view &&
		ce.roundState.LockedQC().BlockHash == req.parent &&
		ce.isLeader(ce.myIndex, req.view, ce.validatorSet()) &&
		ce.roundState.Phase() == PhaseWaitingForProposal && ce.productionRefusedLocked(req.view) == ""
	ce.mu.Unlock()
	if !ok || (s.ctx != nil && s.ctx.Err() != nil) {
		log.Info("hotstuff: lost leader build not rebuilt, the view or the lock no longer allows its proposal",
			"view", uint64(req.view), "parent", parent.Hex()[:12], "retries", req.retries)
		s.lastTrigger = nil
		return
	}
	req.retries++
	metricLeaderBuildRetried.Inc()
	log.Warn("hotstuff: rebuilding a leader block lost to a passive apply",
		"view", uint64(req.view), "parent", parent.Hex()[:12], "retry", req.retries, "tMs", time.Now().UnixMilli())
	s.triggerBlockProduction(req.view, req.parent)
}

// buildOnMovedLock runs only on the output loop. The lock moved within view: the build
// parked or running for the former lock's block is of no use, so the leader gate and the
// build run again on the present lock, unless they already did. The parked request is
// replaced. A block already sealed on the former lock is refused by the push gate or by
// onBlockReady.
func (s *Service) buildOnMovedLock(view ViewNumber) {
	ce := s.consensusEngine()
	if ce == nil || s.blockProducer == nil {
		return
	}
	ce.mu.Lock()
	ok, parent := ce.mayBuildLocked(view), ce.roundState.LockedQC().BlockHash
	ce.mu.Unlock()
	if !ok || s.pendingProduction.is(view, parent) || s.lastTrigger.is(view, parent) {
		return
	}
	metricLeaderBuildLockMoved.Inc()
	log.Info("hotstuff: the lock moved within the view, building on its block", "view", uint64(view), "parent", parent)
	s.triggerBlockProduction(view, parent)
}

// consensusEngine is the engine behind s.engine, nil when either is unset.
func (s *Service) consensusEngine() *ConsensusEngine {
	if s.engine == nil {
		return nil
	}
	return s.engine.Engine()
}

type productionRequest struct {
	view    ViewNumber
	parent  types.Hash
	base    rawdb.CommittedBase
	retries int // lost-build rebuilds for this trigger (lastTrigger only)
}

func (r *productionRequest) is(view ViewNumber, parent types.Hash) bool {
	return r != nil && r.view == view && r.parent == parent
}

// retryBlockProduction runs only on the output loop. Import notifications are
// coalesced wakeups, not authorization to build: the pending view, leader and
// lock must still match, and triggerBlockProduction repeats every sync gate.
func (s *Service) retryBlockProduction() {
	req := s.pendingProduction
	if req == nil || s.blockProducer == nil {
		return
	}
	ce := s.engine.Engine()
	ce.mu.Lock()
	current := !ce.removed && ce.isMember() && ce.roundState.CurrentView() == req.view &&
		ce.roundState.LockedQC().BlockHash == req.parent && ce.isLeader(ce.myIndex, req.view, ce.validatorSet())
	ce.mu.Unlock()
	if !current || s.ctx.Err() != nil {
		s.pendingProduction = nil
		return
	}
	s.triggerBlockProduction(req.view, req.parent)
}

// Service is the integration layer that connects the HotStuff consensus engine
// with the P2P network, persistence, and block production.
//
// It runs four goroutines:
//  1. Output processor — dispatches EngineOutput actions
//  2. Message subscriber — reads gossip messages and feeds to engine
//  3. Pacemaker loop — manages view timeout events
//  4. State persister — periodically saves consensus state to DB
type Service struct {
	voteDB             kv.RwDB
	voteStorePath      string
	voteStoreBinding   []byte
	voteStoreRequested bool
	// operatorVoteFloor is the AM43 rule 7 operator floor
	// (--consensus.vote-floor); nil = not set. Zero is a valid floor: a key
	// that never signed anything (a fresh key on a fresh datadir).
	operatorVoteFloor *ViewNumber
	// firstStartHead is --consensus.first-start-head, nil = not set.
	// replayStart: this start is from that head (replay_start.go).
	firstStartHead *NamedHead
	replayStart    bool
	// floorEntryMode is the --consensus.floor-entry prototype switch
	// (floor_entry.go); off by default.
	floorEntryMode FloorEntryMode
	// viewReportMinFloor is CP1's VAT(q + 1) on a datadir started from a
	// snapshot bundle (zero otherwise): the V14-1 floor is never below it.
	viewReportMinFloor ViewNumber
	// floorFromReports: see AllowFloorFromReports. Never on disk.
	floorFromReports bool
	// viewCertArmAtStart: this start sends no AM42 announce (journal-less or
	// CP1), so R3(a) arms at the start view (view_cert draft 7).
	viewCertArmAtStart bool
	// journalStart: the start found a vote journal, so AM42 item 1
	// announces the stored view once the first peer is up.
	journalStart bool
	// restartLockGuardOff skips the restart lock guard (restart_lock_guard.go).
	// TEST-ONLY: set only by the AM48 vector harness (am48_vote_order_test.go)
	// for rows that journal vote watermarks with no lock behind them, which no
	// honest record holds. Never set by an env var, flag, config field or
	// exported setter; NewService leaves it false.
	restartLockGuardOff bool
	// viewCertClient is the R3 asker, nil when this node does not ask.
	viewCertClient *ViewCertClient
	// AM42 transport: the network (nil: gossip only), the receiver's rate
	// limit, and the Timeouts it delivered (checked by the gossip path).
	consensusMsgNet   ConsensusMsgNetwork
	consensusMsgLimit *consensusMsgLimiter
	// consensusMsgSend is the sender's per-peer back-off state.
	consensusMsgSend consensusMsgSendState
	// consensusMsgVerifySlots bounds concurrent transport signature checks.
	consensusMsgVerifySlots chan struct{}
	// consensusMsgGossipForwardOnly counts gossip copies forwarded but not
	// handed to the engine because the AM42 transport delivered them.
	consensusMsgGossipForwardOnly atomic.Uint64
	ownTimeout                    ownTimeout // msg_repeat.go
	voteStoreClose                sync.Once
	engine                        *HotStuff
	p2p                           P2PPublisher
	db                            kv.RwDB

	// memberGate is the consensus member gate on the direct streams
	// (member_gate.go); nil = off. Set before Start (SetMemberGate) and read
	// without a lock after.
	memberGate *memberGate
	// decodeProbe, when set (tests only), is called with the entry name
	// right before a direct-stream consensus message is decoded.
	decodeProbe func(entry string)
	// refusals is the per-peer rate-limited log of refused direct-stream
	// consensus messages (refusal_log.go).
	refusals refusalLogger
	// staleMembers samples refused non-members on the direct streams for
	// validators missing from the member list (stale_members.go).
	staleMembers staleMemberDetector

	gossipTopic  string // fully qualified gossip topic string
	rpcTopic     string // fully qualified RPC topic string
	h2V4Identity *H2V4ChainIdentity

	// passed and checkCost serve judgeMessage (gossip_validator.go).
	passed    *passedMessages
	checkCost *checkBudget
	far       *farMessages
	arrived   *arrivals // arrived.go

	decodeFailures atomic.Uint64 // inbound consensus messages that did not decode

	blockProducer    BlockProducer
	blockFetcher     BlockFetcher
	slashingExecutor *SlashingExecutor

	// Only the output loop accesses pendingProduction. Import goroutines send
	// bounded wakeups after the persisted applied-state check, even when the
	// early execution notification already populated the vote dedup cache.
	pendingProduction *productionRequest
	productionRetry   chan struct{}
	// startViewQueued: the start entered its view by a stored CommitQC, so an
	// OutputViewChanged that starts the production is in the queue. Set in Start.
	startViewQueued bool
	// commitAsk asks the peers for a CommitQC (commit_ask.go). Set before Start.
	commitAsk commitAsk
	// The certificate of the snapshot the member joined from (marker_view.go).
	snapshotQC      *QuorumCertificate
	snapshotHeaders []*block.Header
	// lastTrigger is the last leader build handed to the producer (output
	// loop only); leaderBuildRetry carries the parent of a build the miner
	// lost to a passive apply (see retryLeaderBuild).
	lastTrigger      *productionRequest
	leaderBuildRetry chan types.Hash

	// Rotor single-hop relay for proposal broadcast.
	rotor *Rotor

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Pending block hashes requested by OutputExecuteBlock, waiting for gossip import.
	// Protected by pendingMu (accessed from output goroutine + sync goroutine).
	pendingMu         sync.Mutex
	pendingExecutions map[types.Hash]struct{}

	// notifiedImports dedups EventBlockImported: an uncommitted leader block is
	// re-gossiped once per failing view by every peer, so the same hash arrives
	// tens of times a second. Notifying the engine once per hash (bounded FIFO)
	// stops that storm from spinning the engine mutex and starving the vote path.
	// Protected by pendingMu.
	notifiedImports map[types.Hash]struct{}
	notifiedFIFO    []types.Hash
	// notifiedEarly (AM35, profile 1): hashes in notifiedImports that the
	// engine learned only from the EARLY executed notice, before the block's
	// write was durable. The first post-persist NotifyBlockImported for such
	// a hash still reaches the engine, as the durable notice the commit vote
	// waits for. Evicted with notifiedFIFO. Protected by pendingMu.
	notifiedEarly map[types.Hash]struct{}

	// pendingCommits are committed blocks whose CommitToCanonical was deferred
	// because the block hadn't arrived yet (pending_commits.go). Retried when
	// that block or its parent imports, and by a ticker —
	// without the retry, nodes that missed the commit-time import never mark
	// the height canonical (observed on-disk: canonical rows missing on 6/7
	// nodes at the first view-changed height). A set, not one slot: a follower
	// that hears several Decides before their bodies must retry every one,
	// not only the last (n42-rs loop149/loop154 hit exactly that with the
	// deferred-execution rule, where the vote no longer waits for the body).
	// Protected by pendingMu.
	pendingCommits map[types.Hash]*pendingCommit
	// pendingLookAll: a commit succeeded since the ticker last looked at those
	// above the applied head. Protected by pendingMu.
	pendingLookAll bool
	linkWaits      linkWaits // commit_link.go

	// A CommitQC may arrive before this node executes the committed block. Keep
	// the consecutive failed execution observations so a leader does not extend
	// a persistently unexecutable committed parent. Protected by pendingMu.
	unexecutedCommitHash     types.Hash
	unexecutedCommitFailures uint8

	// Epoch schedule for pre-staging future validator sets (loaded from file).
	epochSchedule *EpochSchedule

	// syncQCs caches strict header-QC verdicts for the sync importer
	// (sync_anchor.go).
	syncQCs syncQCCache
	// anchorCerts are the certificates of the ranges to come (pulled_blocks.go).
	anchorCerts anchorCerts

	// P2P peer refresh callback on epoch transition (injected by node.go).
	peerRefreshFn func()

	// Rate-limit state persistence (persist every N views or on commit).
	lastPersistedView atomic.Uint64
	persistInterval   uint64

	// safetyHalted is set by a conflicting commit (safety_halt.go): no block
	// production and no outbound consensus message afterwards.
	safetyHalted atomic.Bool
	// haltUnwritten: a halt that is not wholly on disk yet.
	haltUnwritten atomic.Pointer[haltRecord]
	// haltRecording counts halts being put together, and haltOnDisk is the record
	// whose evidence is on disk although its file text is still to be put right.
	haltRecording atomic.Int32
	haltOnDisk    atomic.Pointer[haltRecord]
	// haltBody is the halt file as the start found it.
	haltBody []byte
	// haltMu is held while one is written. Nobody waits for it with the engine mutex held.
	haltMu sync.Mutex
	// forkNoted are the certificates of the evidence of a found fork that is on disk or on its
	// way there, nil without one. There are none for evidence that cannot be read.
	forkNoted atomic.Pointer[[]QuorumCertificate]
	// recordDirty asks watchRecord to clean the record (other_chain.go).
	recordDirty chan struct{}
	// executionHeld: the committed block that the own execution refused, in this run or an
	// earlier one (own_execution.go). executionMu is held while it changes, together with
	// its row; executionUnwritten: the row is still to be written.
	executionHeld      atomic.Pointer[executionNote]
	executionMu        sync.Mutex
	executionUnwritten bool
	// executionAsked wakes watchUndecidedCommit for a refusal that the engine met.
	executionAsked chan struct{}
	// conflictRecorded: a halt for commits on two chains is recorded, by this run or in the
	// file that the start found.
	conflictRecorded atomic.Bool
	// kindHalts are the halts of other kinds that are not in the file yet, guarded by
	// kindMu; kindsUnwritten is their number.
	kindMu         sync.Mutex
	kindHalts      []kindHalt
	kindsUnwritten atomic.Int32
	// restoreHalted is set when a lock kept unverified at restore failed a
	// later authoritative check (AM50): no outbound consensus message, the
	// service context is cancelled, and the failure marker refuses the next
	// start. Also set, without the marker, when the end of an abstention
	// reached one of two stores (errEndHalfWritten).
	restoreHalted atomic.Bool
}

// NewService creates a new HotStuff service.
func NewService(engine *HotStuff, p2p P2PPublisher, db kv.RwDB, gossipTopic, rpcTopic string) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		engine:            engine,
		p2p:               p2p,
		db:                db,
		gossipTopic:       gossipTopic,
		rpcTopic:          rpcTopic,
		rotor:             NewRotor(3),
		ctx:               ctx,
		cancel:            cancel,
		persistInterval:   10,
		pendingExecutions: make(map[types.Hash]struct{}),
		notifiedImports:   make(map[types.Hash]struct{}),
		notifiedEarly:     make(map[types.Hash]struct{}),
		productionRetry:   make(chan struct{}, 1),
		leaderBuildRetry:  make(chan types.Hash, 4),
		recordDirty:       make(chan struct{}, 1),
		passed:            newPassedMessages(),
		checkCost:         newCheckBudget(nil, time.Now()),
		far:               newFarMessages(nil),
	}
	s.arrived = newArrivals(s.checkCost)
	return s
}

// SetBlockProducer sets the block producer for leader-driven block production.
func (s *Service) SetBlockProducer(bp BlockProducer) {
	s.blockProducer = bp
	if src, ok := bp.(LeaderBuildFailureSource); ok {
		src.SetLeaderBuildFailedHook(s.noteLeaderBuildFailed)
	}
}

// SetBlockFetcher sets the fetch-on-miss block fetcher (sync layer).
func (s *Service) SetBlockFetcher(bf BlockFetcher) {
	s.blockFetcher = bf
	if s.engine != nil {
		s.engine.setAppliedProbe(s.ownBlockApplied)
	}
}

// SetSlashingExecutor injects the equivocation slashing executor.
func (s *Service) SetSlashingExecutor(se *SlashingExecutor) {
	s.slashingExecutor = se
}

// SetEpochSchedule sets the epoch schedule for pre-staging future validator sets.
func (s *Service) SetEpochSchedule(schedule *EpochSchedule) {
	s.epochSchedule = schedule
}

// SetPeerRefreshFn sets the callback invoked on epoch transitions to refresh
// P2P validator peer bindings (Rust: replace_expected_validator_peers_reliable).
func (s *Service) SetPeerRefreshFn(fn func()) {
	s.peerRefreshFn = fn
}

// SetMemberGate configures the consensus member gate (member_gate.go) on
// the direct streams. It must be called before Start; an empty member list
// leaves the gate off.
func (s *Service) SetMemberGate(cfg MemberGateConfig) {
	var self peer.ID
	if p, ok := s.p2p.(interface{ PeerID() peer.ID }); ok {
		self = p.PeerID()
	}
	g := newMemberGate(cfg, self)
	if g != nil {
		g.disconnect = s.cutPeer
	}
	s.memberGate = g
}

// cutPeer denies (deny > 0) and disconnects pid through the P2P layer, when
// it offers either.
func (s *Service) cutPeer(pid peer.ID, deny time.Duration) {
	if d, ok := s.p2p.(peerDenier); ok && deny > 0 {
		d.DenyPeerFor(pid, deny)
	}
	if d, ok := s.p2p.(peerDisconnector); ok {
		if err := d.Disconnect(pid); err != nil {
			log.Debug("hotstuff: disconnect over-budget peer failed", "peer", pid, "err", err)
		}
	}
}

// noteGateRefusal logs a member gate refusal (rate-limited per peer).
func (s *Service) noteGateRefusal(from peer.ID, v gateVerdict, via string) {
	reason := refuseNonMember
	if v == gateOverBudget {
		reason = refuseOverBudget
	}
	s.refusals.note(from, reason, via, nil)
}

// probeDecode calls the test decode probe, if any.
func (s *Service) probeDecode(entry string) {
	if s.decodeProbe != nil {
		s.decodeProbe(entry)
	}
}

// SetH2V4Identity enables publication of chain-bound Decide proofs for
// cross-client observers. Consensus messages continue on the existing topic.
func (s *Service) SetH2V4Identity(identity H2V4ChainIdentity) {
	s.h2V4Identity = &identity
}

// Start begins the service goroutines.
func (s *Service) Start() error {
	// AM50 design lesson 1: the failure marker refuses every start.
	if err := CheckRestoreFailureMarker(s.engine.DataDir()); err != nil {
		return err
	}
	if s.engine.Engine() == nil {
		return fmt.Errorf("hotstuff: consensus engine not initialized, call InitEngine first")
	}
	s.engine.Engine().SetRestoreFailureSink(s.restoreFailureSink)
	s.restoreSafetyHalt(s.engine.DataDir())
	if err := s.restoreExecutionNote(s.engine.DataDir()); err != nil {
		return err
	}
	s.engine.Engine().setSafetyHalted(s.SafetyHalted)
	s.guardExecution(s.engine.Engine())
	s.engine.Engine().setForkHalt(s.haltOnFoundFork(s.engine.DataDir()))
	if err := s.checkVoidStart(); err != nil {
		return err
	}
	if err := s.checkReplayRecord(false); err != nil {
		return err
	}
	if err := s.openVoteStore(); err != nil {
		return err
	}
	started := false
	defer func() {
		if !started {
			s.closeVoteStore()
		}
	}()

	// AM46: the anchor inputs are wired before the restart arm.
	s.wireProfile1ViewTimer()
	// Try to recover persisted state.
	if s.db != nil {
		if err := s.recoverState(); err != nil {
			return fmt.Errorf("recover durable consensus state: %w", err)
		}
	}
	if err := s.applyVoidFloor(s.engine.Engine()); err != nil {
		return err
	}
	if err := s.seedVoteStore(); err != nil {
		return err
	}

	// Install the durable vote journal before any event can be processed. From
	// here on every vote this node casts is on disk before it goes on the wire.
	if ce := s.engine.Engine(); ce != nil {
		ce.SetVoteJournal(s)
		s.guardAbstentionEnd(ce)
		s.watchOwnMessages(ce)
	}

	// The CommitQCs in stored headers count like those of the record.
	if ce := s.engine.Engine(); ce != nil {
		view := ce.CurrentView()
		if err := s.writeMissingMarker(); err != nil {
			return fmt.Errorf("write the missing committed-head marker: %w", err)
		}
		s.takeSnapshotCommit(ce)
		s.takeStoredCommits()
		ce.compareLateCommits()
		ce.waitAfterOwnHalt()
		s.startViewQueued = ce.CurrentView() != view
		s.commitConflictFound(ce.commitAgainstLock())
	}

	// A restored committed QC that conflicts with the own chain halts here,
	// before anything is sent or signed.
	watch := new(undecidedCommitWatch)
	s.checkUndecidedCommit(watch, time.Now())
	s.tryCleanRecord()

	// Auto-stop pacemaker timer on service shutdown.
	if ce := s.engine.Engine(); ce != nil {
		ce.Pacemaker().WatchContext(s.ctx)
	}

	// Register Rotor relay stream handler for direct validator messaging.
	s.setupRotorStreamHandler()

	// V14-1: serve view reports; request them while abstaining (AM43).
	s.startViewReports()
	// TC gap rule: serve view certificates; ask for them (R3).
	s.startViewCerts()
	// AM42 transport: Timeouts point to point.
	s.startConsensusMsgs()

	// Consensus member gate: gauges, and the ungated warning on profile 1.
	reportMemberGate(s.memberGate, s.engine.chainConfig.IsProfile1())
	if ce := s.engine.Engine(); ce != nil {
		metricCurrentView.Set(ce.CurrentView()) // until the first view change
		vs := ce.p1SetHint.Load()
		if vs == nil {
			vs = ce.CurrentValidatorSet()
		}
		if vs != nil {
			reportMemberListSize(s.memberGate, int(vs.Len()), ce.MyIndex())
		}
	}

	s.wg.Add(5)
	go s.watchRecord()
	go s.watchUndecidedCommit(watch)
	go s.processOutputs()
	go s.pacemakerLoop()
	go s.subscribeMessages()
	s.startConsensusPeersWatch(consensusPeersPoll)
	s.startAnnounceStartView()
	s.startCommitAsk()

	log.Info("HotStuff service started",
		"view", s.engine.Engine().CurrentView(),
		"validators", s.engine.Engine().ValidatorCount())
	started = true
	return nil
}

// Stop gracefully shuts down the service.
func (s *Service) Stop() {
	s.cancel()
	s.wg.Wait()
	s.writeHaltAgain()

	// Final state persist. NOT on s.ctx — that was just cancelled, and MDBX
	// will not begin a write transaction on a cancelled context.
	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		s.persistStateCtx(ctx)
		cancel()
		s.tryCleanRecord()
	}
	s.closeVoteStore()

	log.Info("HotStuff service stopped")
}

// produceForStartView builds for the view the engine starts in when this
// node leads it. Production is otherwise triggered only by OutputViewChanged,
// which the start view never emits, so a leader of its start view (genesis
// view 1, or the view a whole set restarts in) built nothing and the view
// timed out (mxb1/mxb2 VIEW 1). Profile 1 only: there the production
// refusals (floor, timed-out view, Round-1 commitment, sealed-view
// reservation) keep a restart into a view this node already proposed in from
// building a second block; other chains have no such guard. Runs on the
// output goroutine, which owns pendingProduction.
func (s *Service) produceForStartView() {
	ce := s.consensusEngine()
	if ce == nil || s.blockProducer == nil || s.startViewQueued {
		return
	}
	ce.mu.Lock()
	p1 := ce.profile1()
	ce.mu.Unlock()
	if !p1 || !ce.IsCurrentLeader() {
		return
	}
	view := ce.CurrentView()
	log.Info("hotstuff: leading the start view, building", "view", uint64(view))
	s.triggerBlockProduction(view, ce.LockedQC().BlockHash)
}

// processOutputs reads EngineOutput actions and dispatches them.
func (s *Service) processOutputs() {
	defer s.wg.Done()

	s.produceForStartView()
	for {
		select {
		case <-s.ctx.Done():
			return
		case output := <-s.engine.OutputCh():
			// S17 (docs/QS_BLOCK_TIME_BUDGET.md 6ck): t_deq, the moment this
			// serial loop dequeues the output -- emit2Deq = t_deq - t_emit.
			// Nil unless the message actually carries a t_emit (i.e. the
			// diagnostic is on), so the zero-value case costs one time.Now().
			var tDeq time.Time
			if contentionDiagEnabled && !output.EmittedAt.IsZero() {
				tDeq = time.Now()
			}
			s.handleOutput(output, tDeq)
		case <-s.productionRetry:
			s.retryBlockProduction()
		case parent := <-s.leaderBuildRetry:
			s.retryLeaderBuild(parent)
		}
	}
}

func (s *Service) handleOutput(output EngineOutput, tDeq time.Time) {
	if s.haltDropsOutput(output) {
		log.Debug("hotstuff: output dropped, node halted on a conflicting commit", "type", output.Type, "view", output.View)
		return
	}
	switch output.Type {
	case OutputBroadcast:
		// Off the serial output loop: handleOutput also runs heavyweight work
		// inline (CommitToCanonical unwind+re-execute, persistState MDBX
		// commits), and PublishToTopic can spin up to 30s waiting for topic
		// peers on a degraded mesh. A vote/timeout broadcast queued behind
		// either misses its view window and the round times out — liveness
		// death spiral. Gossip publish is concurrency-safe, and every message
		// carries its view, so cross-message ordering is not load-bearing
		// (the proposal's block-data pre-broadcast stays ordered inside the
		// same goroutine).
		go func(out EngineOutput, deq time.Time) {
			// Leader: broadcast block data via gossip BEFORE sending Proposal,
			// so followers can import the block and vote on it.
			if out.Message != nil && out.Message.Type == MsgProposal {
				s.broadcastBlockData(out.Hash)
			}
			s.handleBroadcast(out, deq)
		}(output, tDeq)
	case OutputSendToValidator:
		go s.handleSendToValidator(output, tDeq)
	case OutputExecuteBlock:
		// A Proposal references this block. When it is imported (via direct push
		// or fetch), NotifyBlockImported fires EventBlockImported and the engine
		// casts its import-gated vote.
		log.Debug("hotstuff: execute block requested", "hash", output.Hash)
		s.pendingMu.Lock()
		s.pendingExecutions[output.Hash] = struct{}{}
		s.pendingMu.Unlock()
		// Fetch-on-miss: if we don't already have the proposed block (its direct
		// push was dropped), fetch it by hash so we can import and vote. Without
		// this, a single dropped push stalls the view to the full timeout and the
		// chain head never advances. FetchBlockByHash is a no-op if we have it.
		if s.blockFetcher != nil {
			// View 0: a certificate names the block, not a proposal.
			if f, ok := s.blockFetcher.(proposedBlockFetcher); ok && output.View > 0 {
				f.FetchProposedBlock(output.Hash, uint64(output.View))
			} else {
				s.blockFetcher.FetchBlockByHash(output.Hash)
			}
		}
	case OutputRebuild:
		// AM38 item 6: the engine dropped this leader's re-proposal (header
		// view at or below the lock) and wants a fresh block for the same
		// view. Only while that view is still current and led by this node;
		// the parent is the lock's block, as at a view change.
		if s.blockProducer != nil {
			ce := s.engine.Engine()
			if ce.CurrentView() == output.View && ce.IsCurrentLeader() {
				log.Info("hotstuff: re-proposal superseded, building a fresh block for the view (AM38)",
					"view", uint64(output.View), "parent", output.Hash)
				s.triggerBlockProduction(output.View, ce.LockedQC().BlockHash)
			}
		}
	case OutputLockMoved:
		s.buildOnMovedLock(output.View)
	case OutputSpeculativeBuild:
		// Advisory: this node leads the next view; start building on the block
		// it just voted for so the proposal is ready at the view change. The
		// producer may drop or abort the guess at any time.
		if ce := s.consensusEngine(); ce != nil {
			if reason := ce.ProductionRefused(output.View); reason != "" {
				noteProductionRefused(output.View, reason, "speculative")
				break
			}
		}
		if sp, ok := s.blockProducer.(SpeculativeBlockProducer); ok && sp != nil {
			sp.PrepareSpeculativeBlock(output.Hash)
		}
	case OutputBlockCommitted:
		if s.commitPlace(output.Hash) != nil {
			break
		}
		log.Info("hotstuff: block committed", "view", output.View, "hash", output.Hash)
		// Post-commit phase timings — OBSERVABILITY ONLY. Both steps run inline
		// on the serial output loop and each opens its own MDBX write tx (a
		// second and third fsync for the block), so they belong in the
		// block-write cost picture alongside "blockwrite phases".
		tObserve := time.Now()
		applied, _, number := s.observeCommittedExecution(output.Hash, true)
		updateMetricsCommittedNumber(number)
		// The committed hash is an anchor for the sync importer (S1): a
		// held, unexecuted catch-up tail below it may now be executed.
		if a, ok := s.blockFetcher.(interface{ NoteCommitAnchor(types.Hash, uint64) }); ok {
			a.NoteCommitAnchor(output.Hash, number)
		}
		if !applied {
			s.requestCommittedCatchUp(output.Hash, number)
		}
		dObserve := time.Since(tObserve)
		var dCanon, dPersist time.Duration
		// Make the committed block the canonical head so every node's chain follows
		// the single committed chain (the miner may have locally inserted a
		// different same-height candidate via resultLoop). Skipped silently if the
		// block isn't in the DB yet — it reconciles on a later commit / future-block
		// import once the block arrives via direct push.
		// Mark pending reconfigurations as committed now that the block has a
		// CommitQC. Hoisted ABOVE canonicalization so the state snapshot taken
		// below observes it: that snapshot must be resolved before any write
		// transaction opens, and the canonicalization transaction is now where
		// the state gets written. Safe to move — the CommitQC is what makes the
		// reconfiguration committed, and it exists here whether or not the local
		// canonical table has caught up; this ran unconditionally before too.
		if rm := s.engine.Engine().ReconfigManager(); rm != nil && rm.HasPendingChanges() {
			rm.MarkCommitted()
		}
		// Persist the consensus state INSIDE the canonicalization transaction
		// when the producer supports it: one write transaction per committed
		// block instead of two. It also closes a crash window — canonical head
		// and consensus state now move together, where a crash between the two
		// transactions used to leave a node whose persisted view/lock did not
		// match its applied chain.
		hook := s.newStateHook()
		cw, canMerge := s.blockProducer.(CanonicalCommitterWithTx)
		var cErr error
		if s.blockProducer != nil {
			tCanon := time.Now()
			// Kept before the try: a notice that comes meanwhile must find it.
			s.keepPendingCommit(output.Hash, output.View)
			if canMerge && hook != nil {
				cErr = cw.CommitToCanonicalWith(output.Hash, hook.run)
			} else {
				cErr = s.blockProducer.CommitToCanonical(output.Hash)
			}
			s.pendingCommitTried(output.Hash, cErr)
			if s.handleCommitConflict(cErr, output.View, output.Hash, "decide") {
				// Refused and halted; never retried as a pending commit.
			} else if cErr == nil {
				s.dropCoveredCommits()
				s.engine.Engine().NoteCommittedOnOwnChain(output.Hash)
				s.recheckCommittedHeadWaits()
			}
			dCanon = time.Since(tCanon)
		}
		updateMetricsBlockCommitted(output.View)
		tPersist := time.Now()
		// The hook must have completed AND the enclosing transaction must have
		// committed. Update invokes the hook before tx.Commit, so hook.done alone
		// can be true when the final MDBX commit fails and rolls every write back.
		// In every other case the state still has to reach disk, so fall back to
		// its own transaction.
		if stateHookCommitted(hook, cErr) {
			s.lastPersistedView.Store(hook.view)
		} else {
			s.persistState()
		}
		dPersist = time.Since(tPersist)
		log.Info("hotstuff: commit phases",
			"view", output.View, "observe", dObserve, "canon", dCanon, "persist", dPersist,
			"total", time.Since(tObserve))

		// Process pending equivocation slashing.
		if s.slashingExecutor != nil {
			if n, err := s.slashingExecutor.ProcessPendingSlashing(s.ctx); err != nil {
				log.Error("hotstuff: slashing execution failed", "err", err)
			} else if n > 0 {
				log.Warn("hotstuff: validators slashed for equivocation", "count", n)
			}
		}

		// Block randomness is NOT fed to the EVM from here anymore: the
		// 0x0302 beacon reads the header's PrevRanDao (consensus-committed,
		// identical for leader/followers/replay). A process-local feed keyed
		// by whatever QC this node last observed diverged between roles and
		// was unreproducible at replay.
	case OutputOlderCommitQC:
		if lc, ok := s.blockProducer.(CommitLineageChecker); ok {
			onChain, err := lc.CommitLineage(output.Hash)
			if !s.handleCommitConflict(err, output.View, output.Hash, "older commit") && !onChain {
				log.Info("hotstuff: an older committed block is not placed on the own chain yet", "view", output.View, "block", output.Hash)
				s.engine.Engine().ForgetOlderCommit(output.Hash)
			}
		}
	case OutputViewChanged:
		s.pendingProduction = nil
		log.Debug("hotstuff: view changed", "view", output.View)
		updateMetricsViewChanged(output.View)
		// Clear stale pending executions from previous view.
		s.pendingMu.Lock()
		for k := range s.pendingExecutions {
			delete(s.pendingExecutions, k)
		}
		s.pendingMu.Unlock()
		// Trigger block production immediately if we are the new leader. NO delay:
		// views can rotate faster than the old FastPropose delay (~200ms), and any
		// delay lets the view advance past us — after which IsCurrentLeader is false
		// and production is skipped, so the miner never produces and HotStuff spins
		// on non-miner proposals while the chain head never advances. Direct block
		// push (resultLoop) makes the old gossip-warmup delay unnecessary.
		isLeader := s.engine.Engine().IsCurrentLeader()
		log.Info("hotstuff: view changed", "view", output.View, "isLeader", isLeader, "hasProducer", s.blockProducer != nil, "tMs", time.Now().UnixMilli())
		if isLeader && s.blockProducer != nil {
			// Sync-gate: a validator whose local head trails the network must NOT
			// produce a block. It would build on a stale head and self-fork —
			// spawning a rogue candidate that, once its view is committed
			// elsewhere, propagates and destabilizes the whole network (observed
			// live: a reseeded node produced its own block one above its stale
			// head the instant it started, before view/range sync caught up).
			// Catch up first; a later view we lead will find us current.
			// Extend the LockedQC (HighQC) block — HotStuff-2's safety rule. A
			// leader that extends its own local head instead proposes on top of
			// an UNCOMMITTED same-height candidate, and the network oscillates
			// between sibling branches without ever forming a quorum.
			lq := s.engine.Engine().LockedQC()
			s.triggerBlockProduction(output.View, lq.BlockHash)
		}
		// Rate-limited persistence.
		if output.View-s.lastPersistedView.Load() >= s.persistInterval {
			s.persistState()
		}
	case OutputEpochStaged:
		// Persist staged validator set for crash recovery (fixes Property 7b).
		log.Info("hotstuff: epoch staged, persisting for crash recovery", "epoch", output.NewEpoch, "validators", output.ValidatorCount)
		if s.db != nil {
			if ce := s.engine.Engine(); ce != nil {
				if epoch, validators, f, ok := ce.StagedEpochInfoSafe(); ok {
					if err := s.db.Update(s.ctx, func(tx kv.RwTx) error {
						return SaveStagedEpoch(tx, epoch, validators, f)
					}); err != nil {
						log.Error("failed to persist staged epoch", "err", err)
					}
				}
			}
		}
	case OutputSyncRequired:
		log.Warn("hotstuff: sync required", "localView", output.LocalView, "targetView", output.TargetView)
		// We are behind (a Decide arrived far ahead of our view). Pull the
		// converged chain by range and reorg onto it. Run async so the event
		// loop isn't blocked by InsertChain; CatchUp self-guards against
		// concurrent runs.
		if s.blockFetcher != nil {
			go s.blockFetcher.CatchUp()
		}
	case OutputEquivocationDetected:
		log.Warn("hotstuff: EQUIVOCATION detected",
			"view", output.View, "validator", output.Validator,
			"hash1", output.Hash1, "hash2", output.Hash2)
		updateMetricsEquivocation()
		if DefaultEquivocationStore.RecordOutput(output) {
			if werr := DefaultEquivocationStore.LastWriteError(); werr != nil {
				log.Error("failed to append equivocation evidence log", "err", werr)
			}
		}
		// Persist evidence for future slashing.
		if s.db != nil {
			if err := s.db.Update(s.ctx, func(tx kv.RwTx) error {
				return SaveEquivocationEvidence(tx, output.View, output.Validator, output.EvidenceKind, output.Hash1, output.Hash2)
			}); err != nil {
				log.Error("failed to persist equivocation evidence", "err", err)
			}
		}
	case OutputEpochTransition:
		log.Info("hotstuff: epoch transition", "epoch", output.NewEpoch, "validators", output.ValidatorCount)

		// Persist the now-ACTIVE validator set so a node that restarts after this
		// reconfiguration restores the reconfigured set instead of reverting to the
		// genesis set (in-memory-only reconfig would otherwise leave a restarted node
		// unable to verify QCs from the new set — a chain-stalling bitmap mismatch).
		// Atomically clear the consumed staged record in the same transaction.
		if s.db != nil {
			if ce := s.engine.Engine(); ce != nil {
				// AM50 F1: the record names the set's activation epoch.
				if epoch, validators, f, activation, ok := ce.ActiveSetInfoSafe(); ok {
					if err := s.db.Update(s.ctx, func(tx kv.RwTx) error {
						return activatePersistedEpochRecord(tx, epoch, validators, f, activation)
					}); err != nil {
						log.Error("failed to atomically persist active epoch transition", "err", err)
					}
				} else {
					log.Error("hotstuff: epoch transition has no active validator set; staged epoch retained",
						"epoch", output.NewEpoch)
				}
			}
		}

		// Pre-stage next epoch from schedule (Rust: pre-stage N+1 after activating N).
		if s.epochSchedule != nil {
			if ce := s.engine.Engine(); ce != nil {
				ce.PreStageFromScheduleSafe(s.epochSchedule)
			}
		}

		// Notify P2P layer to refresh validator peer bindings.
		if s.peerRefreshFn != nil {
			s.peerRefreshFn()
		}
	}
}

// handleBroadcast publishes a broadcast output (Proposal/PrepareQC/Decide/
// Timeout/NewView) to the gossip topic, using Rotor's single-hop relay for
// Proposals when available. tDeq is S17's dequeue stamp from processOutputs;
// zero when called from handleSendToValidator's own "gossip is always also
// sent" fallback (that call site records its OWN stamp for MsgVote/
// MsgCommitVote, so this function's tracking -- gated to Proposal/PrepareQC,
// which never arrive via that path -- never double-counts).
func (s *Service) handleBroadcast(output EngineOutput, tDeq time.Time) {
	// Halted since handleOutput let it pass.
	if output.Message == nil || s.p2p == nil || s.haltDropsOutput(output) {
		return
	}
	msgType := output.Message.Type
	trackSend := contentionDiagEnabled && !output.EmittedAt.IsZero() &&
		(msgType == MsgProposal || msgType == MsgPrepareQC)
	var tPub0 time.Time
	path := "gossip only"
	if trackSend {
		defer func() {
			tPub1 := time.Now()
			if eng := s.engine.Engine(); eng != nil {
				eng.recordSendStamp(messageView(*output.Message), msgType, output.EmittedAt, tDeq, tPub0, tPub1, path)
			}
		}()
	}

	if output.Message.Type == MsgDecide && s.h2V4Identity != nil {
		go s.publishH2V4Decide(output.Message)
	}

	data, err := EncodeConsensusMsg(output.Message)
	if err != nil {
		log.Error("hotstuff: failed to encode broadcast message", "err", err)
		return
	}
	// AM42 item 2: a re-broadcast (or the item-1 announce) also goes point to
	// point, since gossip holds back a byte-identical repeat.
	if output.Message.Type == MsgTimeout {
		s.noteOwnTimeout(output.Message, false)
	}
	if output.Direct {
		s.sendConsensusMsgDirect(output.Message)
	}

	// Compress with snappy for gossip.
	var buf bytes.Buffer
	enc := s.p2p.Encoding()
	if _, err := enc.EncodeGossip(&buf, &rawSSZMarshaler{data: data}); err != nil {
		log.Error("hotstuff: failed to encode gossip", "err", err)
		return
	}

	gossipBytes := buf.Bytes()
	topic := s.gossipTopic + enc.ProtocolSuffix()

	// Every consensus message emits one of these, several per view, which made
	// it 15% of all log bytes on this fleet. Broadcasting is the normal case and
	// says nothing on its own; the interesting events (a view that stalls, a
	// message that fails to encode or publish) are logged separately.
	log.Debug("hotstuff: broadcasting consensus message", "type", output.Message.Type, "topic", topic, "bytes", len(gossipBytes))

	if trackSend {
		tPub0 = time.Now()
	}

	// Use Rotor single-hop relay for proposal broadcasts.
	if output.Message.Type == MsgProposal && s.rotor != nil && s.rotor.Enabled() {
		eng := s.engine.Engine()
		if eng == nil {
			_ = s.p2p.PublishToTopic(s.ctx, topic, gossipBytes)
			return
		}
		view := eng.CurrentView()
		vs := eng.CurrentValidatorSet()
		leader := eng.LeaderForView(view, vs)

		var ds DirectSender
		if sender, ok := s.p2p.(P2PDirectSender); ok {
			ds = &serviceSender{sender: sender}
		}

		gossipFn := func(d []byte) error {
			return s.p2p.PublishToTopic(s.ctx, topic, d)
		}

		if err := s.rotor.BroadcastViaRelays(s.ctx, view, vs, leader,
			ds, s.rpcTopic, gossipFn, gossipBytes,
		); err != nil {
			log.Warn("hotstuff: rotor broadcast failed, falling back to gossip", "err", err)
			path = "rotor failed -> gossip"
			_ = s.p2p.PublishToTopic(s.ctx, topic, gossipBytes)
		} else {
			path = "rotor ok"
		}
		return
	}

	if output.Message.Type == MsgTimeout {
		// Timeout messages are deterministic for (view, validator). If the first
		// copy is published while only a startup fragment of the network has
		// subscribed, later copies are suppressed by GossipSub's seen cache and
		// the other validators can remain below TC quorum forever. Wait until
		// enough peers have subscribed to the topic to make a quorum with this
		// node. The wait counts subscribers, not the GossipSub mesh:
		// pubsub.MinTopicSize measures the mesh, which is held near D=8 (pruned
		// above Dhi=12), so from n >= ~14 a quorum-1 target never became ready,
		// every timeout was dropped and the chain halted at its first timed-out
		// view.
		// Bounded: after timeoutPublishMaxWait the timeout is published anyway.
		if eng := s.engine.Engine(); eng != nil {
			peerTarget := timeoutPublishPeerTarget(eng.CurrentValidatorSet().QuorumSize())
			if sp, ok := s.p2p.(SubscribedPublisher); ok && peerTarget > 0 {
				if err := sp.PublishToTopicWhenSubscribed(s.ctx, topic, gossipBytes, peerTarget, timeoutPublishMaxWait); err != nil {
					log.Warn("hotstuff: broadcast failed", "err", err)
				}
				return
			}
		}
	}

	if err := s.p2p.PublishToTopic(s.ctx, topic, gossipBytes); err != nil {
		log.Warn("hotstuff: broadcast failed", "err", err)
	}
}

// SubscribedPublisher is implemented by p2p.Service and the node adapter
// around it: publish once enough peers have subscribed to the topic, or once
// maxWait has passed.
type SubscribedPublisher interface {
	PublishToTopicWhenSubscribed(ctx context.Context, topic string, data []byte, minSubscribers int, maxWait time.Duration) error
}

// timeoutPublishMaxWait bounds how long a timeout waits for topic subscribers
// before it is published regardless.
const timeoutPublishMaxWait = 30 * time.Second

const h2V4GossipTopic = "/n42/h2/4/ssz_snappy"

func (s *Service) publishH2V4Decide(message *ConsensusMsg) {
	data, err := EncodeH2V4Gossip(H2V4Envelope{
		Identity: *s.h2V4Identity,
		// The first interoperable profile is intentionally static-validator.
		// Dynamic validator-change encoding is a later protocol revision.
		ChangesHash: types.Hash{},
		Message:     message,
	})
	if err != nil {
		log.Error("hotstuff: failed to encode H2-v4 Decide", "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
	defer cancel()
	if err := s.p2p.PublishToTopic(ctx, h2V4GossipTopic, data); err != nil {
		log.Debug("hotstuff: H2-v4 Decide publish skipped", "err", err)
	}
}

// timeoutPublishPeerTarget returns the number of remote topic subscribers a
// validator needs before publishing its deterministic timeout. The sender
// processes its own timeout locally, so quorum-1 remote recipients suffice.
func timeoutPublishPeerTarget(quorumSize int) int {
	if quorumSize <= 1 {
		return 0
	}
	return quorumSize - 1
}

// handleSendToValidator sends a targeted output (a prepare/commit vote or a
// timeout), trying Rotor's direct stream first and always ALSO gossiping
// (see the comment above the fallback below). tDeq is S17's dequeue stamp
// from processOutputs; diagnostic and message-type-gated (MsgVote/
// MsgCommitVote only -- Proposal/PrepareQC are tracked in handleBroadcast
// instead, since they arrive here only via OutputBroadcast, not this path).
func (s *Service) handleSendToValidator(output EngineOutput, tDeq time.Time) {
	// Halted since handleOutput let it pass.
	if output.Message == nil || s.p2p == nil || s.haltDropsOutput(output) {
		return
	}

	msgType := output.Message.Type
	trackSend := contentionDiagEnabled && !output.EmittedAt.IsZero() &&
		(msgType == MsgVote || msgType == MsgCommitVote)
	rotorAttempted := false
	var tPub0 time.Time
	if trackSend {
		tPub0 = time.Now()
	}

	directDelivered := false
	// Try direct send if peer registry is available.
	if s.rotor != nil && s.rotor.Enabled() {
		eng := s.engine.Engine()
		if eng != nil {
			vs := eng.CurrentValidatorSet()
			if pid, ok := s.rotor.LookupPeer(vs, output.Target); ok {
				if sender, ok := s.p2p.(P2PDirectSender); ok {
					data, err := EncodeConsensusMsg(output.Message)
					if err == nil {
						// Compress for wire format consistency.
						var buf bytes.Buffer
						enc := s.p2p.Encoding()
						if _, encErr := enc.EncodeGossip(&buf, &rawSSZMarshaler{data: data}); encErr == nil {
							rotorAttempted = true
							if sendErr := sender.SendRawBytes(s.ctx, buf.Bytes(), s.rpcTopic, pid); sendErr == nil {
								s.rotor.RecordVoteDirect()
								s.logVoteRouting()
								directDelivered = true
								// Do not return here. GossipSub is configured StrictNoSign/
								// WithNoAuthor, so learnValidatorPeer can only associate a
								// validator with the last-hop relayer, not authenticate that
								// the mapped peer owns the validator key. A wrong peer can
								// accept the stream successfully and black-hole the vote.
								// Keep direct delivery as a latency optimization, with gossip
								// as the mandatory liveness path until peer bindings are signed.
							}
							// The stream failed — the mapped peer is gone or the
							// connection is dead. Drop the stale mapping now so
							// subsequent sends skip the doomed dial instead of
							// re-timing-out per message; the next gossip message
							// from that validator re-learns the fresh peer.ID
							// (learnValidatorPeer). Safety is unaffected either
							// way — this path already falls back to broadcast.
							if addr, aerr := vs.GetAddress(output.Target); aerr == nil {
								s.rotor.UnregisterValidator(addr)
								log.Debug("hotstuff: dropped stale rotor peer mapping after failed direct send",
									"validator", addr, "peer", pid)
							}
						}
					}
				}
			}
		}
	}

	// Gossip is always sent. It is a fallback when direct delivery failed or no
	// mapping existed, and a safety net when an unauthenticated mapping accepted
	// the direct stream but does not belong to the target validator.
	if s.rotor != nil && !directDelivered {
		s.rotor.RecordVoteFallback()
		s.logVoteRouting()
	}
	// tDeq2 is handleBroadcast's own dequeue-equivalent stamp for this
	// nested gossip send: from this function's perspective the message was
	// already "dequeued" at entry (tDeq), so pass a zero time here to keep
	// handleBroadcast's OWN recordSendStamp (gated to Proposal/PrepareQC)
	// from double-counting a vote passing through it.
	s.handleBroadcast(output, time.Time{})

	if trackSend {
		tPub1 := time.Now()
		path := "gossip only"
		switch {
		case directDelivered:
			path = "rotor ok"
		case rotorAttempted:
			path = "rotor failed -> gossip"
		}
		if eng := s.engine.Engine(); eng != nil {
			eng.recordSendStamp(messageView(*output.Message), msgType, output.EmittedAt, tDeq, tPub0, tPub1, path)
		}
	}
}

// logVoteRouting periodically reports the Rotor direct-send vs fallback ratio
// for targeted vote/timeout sends, so a field deployment can confirm the
// RegisterValidator wiring (see learnValidatorPeer) is actually resolving
// peers — instead of silently falling back to full gossip broadcast for every
// message, as it did before that fix.
func (s *Service) logVoteRouting() {
	direct, fallback := s.rotor.VoteStats()
	total := direct + fallback
	if total <= 5 || total%200 == 0 {
		log.Info("hotstuff: vote routing stats", "direct", direct, "fallback", fallback)
	}
}

// consensusSubscriptionBuffer is the depth of the consensus topic's
// subscription queue. go-libp2p-pubsub hands a message to a subscription
// with a non-blocking send and DROPS it when the queue is full (the
// "subscriber too slow" path, visible only as a pubsub Info log). The
// library default is 32. A leader of an n-member set receives up to n-1
// Round 1 votes (and later n-1 commit votes and n timeouts) in one burst,
// while this loop handles them one at a time under the engine lock with BLS
// verification; at n = 100 the default queue lost about two thirds of a
// view's votes and no QC ever formed (gate 5a). The queue holds pointers,
// so a deep one costs little; this depth covers several views of traffic
// for a set far larger than any profile-1 set.
const consensusSubscriptionBuffer = 16384

// subscribeMessages subscribes to the HotStuff gossip topic and processes incoming messages.
func (s *Service) subscribeMessages() {
	defer s.wg.Done()

	if s.p2p == nil {
		log.Warn("hotstuff: P2P not available, skipping message subscription")
		return
	}

	enc := s.p2p.Encoding()
	topic := s.gossipTopic + enc.ProtocolSuffix()

	// AM36 (profile 1): validate, then forward. The validator must be in
	// place before the subscription delivers anything.
	late, unregister := s.registerConsensusTopicValidator(topic, enc)
	if unregister != nil {
		defer unregister()
		s.wg.Add(1)
		go s.lateGossipLoop(late)
		s.startHeldLoops(topic, enc)
	}

	sub, err := s.p2p.SubscribeToTopic(topic, pubsub.WithBufferSize(consensusSubscriptionBuffer))
	if err != nil {
		log.Error("hotstuff: failed to subscribe to gossip topic", "err", err)
		return
	}
	defer sub.Cancel()

	log.Info("hotstuff: subscribed to gossip topic", "topic", topic, "buffer", consensusSubscriptionBuffer)

	msgCount := 0
	for {
		msg, err := sub.Next(s.ctx)
		if err != nil {
			if s.ctx.Err() != nil {
				return // context cancelled
			}
			log.Warn("hotstuff: gossip receive error", "err", err)
			continue
		}

		msgCount++
		if msgCount <= 5 || msgCount%100 == 0 {
			log.Info("hotstuff: received gossip message", "count", msgCount, "bytes", len(msg.Data))
		}
		// S17: t_rx, taken right after sub.Next() returns. On profile 1 the
		// topic validator (gossip_validator.go) has already decoded the
		// message before pubsub delivered it, so t_rx follows that decode
		// there; elsewhere no validator is registered and sub.Next()
		// returning is the earliest observable point on the gossip path.
		var tRx time.Time
		if contentionDiagEnabled {
			tRx = time.Now()
		}
		if dg, ok := msg.ValidatorData.(*decodedGossip); ok && dg != nil && dg.msg != nil {
			if dg.deliveredByRPC {
				// Forwarded by gossip; the AM42 transport delivered it.
				s.consensusMsgGossipForwardOnly.Add(1)
				continue
			}
			// Decoded and field-checked by the validator: do not decode again.
			s.processConsensusMsg(dg.msg, msg.ReceivedFrom, tRx, tRx, "gossip")
			if dg.done != nil {
				dg.done()
			}
			continue
		}
		_ = s.processGossipMessage(msg.Data, enc, msg.ReceivedFrom, tRx, "gossip")
	}
}

// processGossipMessage is the single entry point for every inbound consensus
// message, whichever transport delivered it: the gossip loop (subscribeMessages)
// and the direct Rotor-relay stream handler (setupRotorStreamHandler) both call
// this. S14 (N42_CONTENTION_DIAG=1): tArrive is the first line of this
// handler -- the network "channel receive" the task asked for -- before
// snappy-decompress/RLP-decode, so downstream contention stamps (see
// contentionStamps in view_timing.go) include decode time in their
// lock-wait figure. Zero time.Time when the switch is off, which every
// downstream stamp already treats as "not measured."
//
// S17 adds rxAt/via: rxAt (t_rx) is the caller's OWN, even earlier stamp --
// right after sub.Next() (gossip) or right after the Rotor stream read
// (direct/relay) -- so rxAt precedes tArrive by exactly this function's own
// call overhead (nothing else runs between them: see the "READERS" finding
// in docs/QS_BLOCK_TIME_BUDGET.md 6cl). via names which transport this
// specific copy arrived on.
//
// It returns processConsensusMsg's error (an error wrapping
// errConsensusField is a stateless-check drop); a message that does not
// decode is reported (noteDecodeFailure) and returns nil.
func (s *Service) processGossipMessage(data []byte, enc encoder.NetworkEncoding, from peer.ID, rxAt time.Time, via string) error {
	var tArrive time.Time
	if contentionDiagEnabled {
		tArrive = time.Now()
	}

	// Decompress snappy.
	raw := &rawSSZMarshaler{}
	if err := s.decodeConsensusGossip(enc, data, raw); err != nil {
		s.noteDecodeFailure("gossip", via, err)
		return nil
	}

	consensusMsg, err := DecodeConsensusMsg(raw.data)
	if err != nil {
		s.noteDecodeFailure("consensus", via, err)
		return nil
	}
	return s.processConsensusMsg(consensusMsg, from, rxAt, tArrive, via)
}

// processConsensusMsg hands one decoded consensus message to the engine. It
// is processGossipMessage after the decode, shared with the gossip path whose
// topic validator decoded the message already (gossip_validator.go).
// errNoEngine: a message arrived before the engine exists.
var errNoEngine = errors.New("hotstuff: no engine")

func (s *Service) processConsensusMsg(consensusMsg *ConsensusMsg, from peer.ID, rxAt, tArrive time.Time, via string) error {
	if contentionDiagEnabled && tArrive.IsZero() {
		tArrive = time.Now()
	}
	// AM36 item 5 on every ingress that reaches the engine (gossip with or
	// without the topic validator, the Rotor stream, the late-gossip loop):
	// a malformed proposal is dropped here, before any use of it. The
	// engine checks it again (processMessage, processProposal).
	if err := checkConsensusMsgJustify(consensusMsg); err != nil {
		s.noteDecodeFailure("fields", via, err)
		return err
	}
	ce := s.engine.Engine()
	if ce == nil {
		return errNoEngine
	}

	// Learn the (validator address, peer.ID) mapping regardless of whether the
	// engine ends up accepting this specific message. Gating registration on
	// ProcessEvent's success made it depend on view-timing races (a gossiped
	// vote/timeout for a view we've already advanced past returns a non-nil
	// ViewMismatchError even though the message is perfectly legitimate and its
	// sender/peer.ID pairing is still true) — in practice that starved the
	// registry and every send stayed on the fallback broadcast path. The
	// mapping only affects routing, not consensus safety (see learnValidatorPeer),
	// so learning it from any successfully decoded message is sufficient.
	// Not from the AM42 transport: any peer may replay an old, validly
	// signed Timeout there, and the sender is not the author.
	if via != "consensus_msg" {
		s.learnValidatorPeer(consensusMsg, from)
	}

	if err := ce.ProcessEvent(ConsensusEvent{
		Type:       EventMessage,
		Msg:        *consensusMsg,
		ReceivedAt: tArrive,
		RxAt:       rxAt,
		Via:        via,
		// The delivering peer (gossip forwarder or direct-stream sender),
		// not the author; kept with the non-leader equivocation record.
		From: string(from),
	}); err != nil {
		log.Debug("hotstuff: message processing error", "type", consensusMsg.Type, "err", err)
		return err
	}
	return nil
}

// noteDecodeFailure reports an inbound consensus message that did not
// decode. Throttled: the first five, then every hundredth.
func (s *Service) noteDecodeFailure(stage, via string, err error) {
	n := s.decodeFailures.Add(1)
	if n <= 5 || n%100 == 0 {
		log.Warn("hotstuff: inbound consensus message failed to decode", "stage", stage, "via", via, "count", n, "err", err)
	}
}

// messageSenderIndex extracts the originating validator index from a decoded
// consensus message, for the message types that carry one. Used by
// learnValidatorPeer to discover which peer.ID a validator address maps to.
func messageSenderIndex(msg *ConsensusMsg) (ValidatorIndex, bool) {
	if msg == nil {
		return 0, false
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		return p.Proposer, true
	case *Vote:
		return p.Voter, true
	case *CommitVote:
		return p.Voter, true
	case *TimeoutMessage:
		return p.Sender, true
	case *NewViewMsg:
		return p.Leader, true
	default:
		return 0, false
	}
}

// learnValidatorPeer records the (validator address, peer.ID) mapping Rotor
// needs for direct sends, inferred from a successfully processed consensus
// message: the message names its sender's validator index, and the pubsub/
// relay-stream layer tells us which peer.ID delivered it. This is the only
// call site that ever feeds Rotor's peer registry — without it the registry
// stays empty forever (as it did before this fix), LookupPeer always misses,
// and every OutputSendToValidator falls back to full gossip broadcast instead
// of the intended leader-direct/relay path.
//
// Precision caveat: on the gossip path, `from` is pubsub's ReceivedFrom — the
// LAST-HOP propagator, which on a sparse mesh may not be the message's author
// (on the direct relay-stream path it always is). A mis-mapping is not a
// safety issue: consensus messages are signature-verified regardless of the
// delivering peer, and handleSendToValidator falls back to broadcast when the
// direct send errors — a bad entry costs one wasted send attempt until the
// author's own next direct/adjacent message overwrites it.
func (s *Service) learnValidatorPeer(msg *ConsensusMsg, from peer.ID) {
	if s.rotor == nil || from == "" {
		return
	}
	idx, ok := messageSenderIndex(msg)
	if !ok {
		return
	}
	ce := s.engine.Engine()
	if ce == nil {
		return
	}
	addr, err := ce.CurrentValidatorSet().GetAddress(idx)
	if err != nil {
		return
	}
	s.rotor.RegisterValidator(addr, from)

	events := s.rotor.RegistrationEvents()
	if events <= 10 || events%200 == 0 {
		log.Info("hotstuff: rotor peer registry", "events", events, "knownPeers", s.rotor.RegisteredPeerCount())
	}
}

// pacemakerLoop manages the view timeout timer.
func (s *Service) pacemakerLoop() {
	defer s.wg.Done()

	for {
		ce := s.engine.Engine()
		if ce == nil {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(time.Second):
				continue
			}
		}

		pm := ce.Pacemaker()
		rearm := pm.RearmChan()
		select {
		case <-s.ctx.Done():
			return
		case <-rearm:
			continue // AM42: the deadline moved; re-arm the timer to it
		case <-pm.TimeoutChan():
			if err := ce.OnTimeout(); err != nil {
				log.Warn("hotstuff: timeout handling error", "err", err)
			}
			updateMetricsTimeout()
		}
	}
}

var journalTrace = os.Getenv("N42_JOURNAL_TRACE") == "1"

// JournalVote implements VoteJournal: it makes a vote commitment durable before
// the engine releases the vote. Called on the ENGINE goroutine with the engine
// mutex held, so it must not touch any locked engine accessor — everything it
// needs is already in state.
func (s *Service) JournalVote(state *ConsensusState) error {
	if s.db == nil {
		return nil // no store configured (tests/embedded): journalling is a no-op
	}
	db, store := s.db, "main"
	if s.voteDB != nil {
		db, store = s.voteDB, "separate"
		// Chaindata decides at a start whether this member abstains and whether
		// a given floor counts (openVoteStore), so it holds the end before
		// anything is signed, the bar of a given floor, and the return to it.
		if state.endsAbstention || state.VoteFloorBarred || state.chaindataFirst {
			if err := s.db.Update(s.ctx, func(tx kv.RwTx) error { return SaveConsensusState(tx, state) }); err != nil {
				return err
			}
		}
	}
	write := func(tx kv.RwTx) error {
		if err := SaveConsensusState(tx, state); err != nil {
			return err
		}
		if s.voteDB != nil {
			return saveVoteEpoch(tx, state.VoteEpoch)
		}
		return nil
	}
	if s.voteDB != nil && state.endsAbstention {
		err := db.Update(s.ctx, write)
		if err == nil {
			return nil
		}
		// Chaindata has the end already, so what this member hears from now on
		// could not make it wait again. The next start copies the end over.
		s.restoreHalted.Store(true)
		if s.cancel != nil {
			s.cancel()
		}
		return fmt.Errorf("%w: %w", errEndHalfWritten, err)
	}
	if !journalTrace {
		return db.Update(s.ctx, write)
	}
	start := time.Now()
	var acquire, save time.Duration
	err := db.Update(s.ctx, func(tx kv.RwTx) error {
		acquire = time.Since(start)
		t := time.Now()
		err := write(tx)
		save = time.Since(t)
		return err
	})
	log.Info("hotstuff: vote journal phases", "store", store, "view", state.View,
		"prepareView", state.LastVotedView, "commitView", state.LastCommitVotedView,
		"prepareHash", state.LastVotedHash.Hex(), "commitHash", state.LastCommitVotedHash.Hex(),
		"acquire", acquire, "save", save, "total", time.Since(start), "err", err)
	return err
}

// persistState saves the current consensus state to the database using the
// service context.
func (s *Service) persistState() { s.persistStateCtx(s.ctx) }

// persistStateCtx is persistState with an explicit context. Shutdown must pass
// a live one: MDBX refuses to open a write transaction on a cancelled context,
// so the "final state persist" in Stop — which runs AFTER s.cancel() — could
// never actually write anything. Every graceful stop therefore left the node
// with whatever the last commit-time persist had stored, which is precisely how
// a restart comes back on a view/lock that no longer matches the applied chain.
// stateHook carries a resolved consensus-state snapshot and the closure that
// writes it. Both engine accessors are resolved when the hook is BUILT, never
// inside the transaction: calling a locked engine accessor while holding the
// MDBX writer lets this goroutine wait on the engine mutex whose holder is
// waiting for that same writer inside JournalVote -- a deadlock that stops the
// node dead.
type stateHook struct {
	run  func(tx kv.RwTx) error
	view uint64
	done bool // set by run on success; read only after the transaction returns
}

// stateHookCommitted reports whether the snapshot reached durable storage in
// the enclosing canonicalization transaction. done only proves the callback
// completed; the outer error proves the subsequent transaction commit did too.
func stateHookCommitted(h *stateHook, commitErr error) bool {
	return h != nil && h.done && commitErr == nil
}

// newStateHook resolves the state to persist. Returns nil when there is
// nothing to persist (no store, no engine).
func (s *Service) newStateHook() *stateHook {
	if s.db == nil {
		return nil
	}
	ce := s.engine.Engine()
	if ce == nil {
		return nil
	}
	// One locked snapshot: view, lock, last-committed QC AND the vote
	// commitments. Reading them field by field could store a lock from one view
	// with a vote from the next -- and omitting the vote fields entirely would
	// CLOBBER the journalled vote history with zeros on the next periodic
	// persist, silently re-opening the equivocation window the journal exists
	// to close.
	state := ce.SnapshotState()
	stagedEpoch, stagedVals, stagedF, hasStaged := ce.StagedEpochInfoSafe()
	h := &stateHook{view: state.View}
	h.run = func(tx kv.RwTx) error {
		if err := SaveConsensusState(tx, state); err != nil {
			return err
		}
		if hasStaged {
			// Staged epoch data rides the same transaction so a crash cannot
			// separate it from the state that refers to it.
			if err := SaveStagedEpoch(tx, stagedEpoch, stagedVals, stagedF); err != nil {
				return err
			}
		}
		h.done = true
		return nil
	}
	return h
}

func (s *Service) persistStateCtx(ctx context.Context) {
	h := s.newStateHook()
	if h == nil {
		return
	}
	if err := s.db.Update(ctx, h.run); err != nil {
		log.Warn("hotstuff: failed to persist state", "err", err)
		return
	}
	s.lastPersistedView.Store(h.view)
}

// recoverEpochState restores the persisted validator-set state after a restart.
// Reconfiguration lives only in memory, so without this a restarted node reverts to
// the genesis set and can no longer verify QCs signed by a reconfigured set — which
// stalls the chain (a "signers bitmap length mismatch" livelock, reproducible by
// crashing a node after a validator add/remove). Restores the ACTIVE set, and any
// committed-but-unactivated STAGED set, before consensus resumes.
func (s *Service) recoverEpochState() error {
	if s.db == nil {
		return nil
	}
	ce := s.engine.Engine()
	if ce == nil {
		return nil
	}
	// A profile-1 chain must have its genesis set in the engine by now
	// (InitEngine -> SetProfile1); without it the check below would be a
	// silent no-op.
	if s.engine.chainConfig.IsProfile1() && ce.profile1SetSafe() == nil {
		return ErrProfile1SetMissing
	}
	var (
		aEpoch uint64
		aVals  []ValidatorInfo
		aF     uint32
		aOk    bool
		aAct   bool
		sEpoch uint64
		sVals  []ValidatorInfo
		sF     uint32
	)
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		var e1 error
		aEpoch, aVals, aF, aAct, aOk, e1 = LoadActiveEpochRecord(tx)
		if e1 != nil {
			return e1
		}
		sEpoch, sVals, sF, e1 = LoadStagedEpoch(tx)
		return e1
	}); err != nil {
		return fmt.Errorf("load persisted epoch state: %w", err)
	}
	// Profile 1 runs on the fixed genesis set (AM5): a persisted record
	// that is not that set fails start-up before anything is restored. The
	// record is not deleted or overwritten. No-op on other chains.
	if aOk {
		if err := ce.profile1PersistedSetError("active", aEpoch, aVals, aF); err != nil {
			return err
		}
	}
	if sVals != nil {
		if err := ce.profile1PersistedSetError("staged", sEpoch, sVals, sF); err != nil {
			return err
		}
	}
	if ce.profile1SetSafe() != nil {
		// Profile 1: the records matched the genesis set the engine already
		// holds, so there is nothing to restore. Their epoch is not taken
		// over either: it would raise the start view to its boundary
		// (recoverState) unchecked; the epoch comes only from the recovered
		// view (RestoreState -> SeedCurrentEpoch).
		return nil
	}
	if aOk && len(aVals) > 0 {
		if err := ce.RestoreValidatorRecord(aEpoch, aVals, aF, aAct); err != nil {
			return err
		}
	}
	if len(sVals) > 0 {
		ce.RestoreStagedEpoch(sEpoch, sVals, sF)
	}
	return nil
}

// dropUnverifiedEntryCertificates removes, from the consensus record in
// chaindata and in the independent vote store (when open), each entry
// certificate that does not verify in THAT store's record: both are written
// by monotonic merges that never lower them, and a store whose own
// certificate verifies keeps it even when the merged record held a higher
// one that did not.
func (s *Service) dropUnverifiedEntryCertificates(ce *ConsensusEngine) error {
	drop := func(tx kv.RwTx) error {
		st, err := LoadConsensusState(tx)
		if err != nil || st == nil {
			return err
		}
		tc, jc, qc, undecided := ce.EntryCertificateFailures(st)
		if !tc && !jc && !qc && !undecided {
			return nil
		}
		return DropEntryCertificates(tx, tc, jc, qc, undecided)
	}
	if err := s.db.Update(s.ctx, drop); err != nil {
		return err
	}
	if s.voteDB != nil {
		return s.voteDB.Update(s.ctx, drop)
	}
	return nil
}

// recoverState loads persisted consensus state and reinitializes the engine.
func (s *Service) recoverState() error {
	if err := s.checkReplayRecord(true); err != nil {
		return err
	}
	if err := s.recoverEpochState(); err != nil {
		return err
	}

	var state *ConsensusState
	var bare bool
	var heard *ownHeard
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		var err error
		if state, err = LoadConsensusState(tx); err != nil {
			return err
		}
		if heard, err = loadOwnHeard(tx); err != nil {
			return err
		}
		if ce := s.engine.Engine(); ce != nil && ce.profile1SetSafe() != nil && ce.isMember() {
			bare, err = floorWithoutLock(tx, state)
		}
		return err
	}); err != nil {
		return err
	}
	// AM43: no record at all is "no journal" (an unreadable or partial one
	// already failed above or in openVoteStore, rule 5).
	noJournal := state == nil
	// Draft 7 R3(a): a start that sends no AM42 announce (journal-less or
	// CP1) arms the view_cert start asks when the start view is set.
	s.viewCertArmAtStart = noJournal
	s.journalStart = !noJournal
	if state == nil {
		state = &ConsensusState{LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}
	}
	if ce := s.engine.Engine(); ce != nil {
		ce.restoreOwnHeard(heard, state.View)
	}
	unsigned := bare || state.movedUnsigned() // before the start raises the view
	// A lock or committed QC above the persisted view is no longer refused
	// here: the AM48 1.5b repair below re-checks it. Records this binary
	// writes through its own message flow never hold one (every crash point
	// keeps L.view <= V and C.view < V, TestRestartE2ERecordInvariant), so
	// that entry guards records from older binaries (a pin binary writes
	// L > V) and damaged or edited records only.
	// The active epoch may have reached disk before its round checkpoint.
	// Never seed an already-restored validator set back into an earlier epoch.
	ce := s.engine.Engine()
	s.loadKeptCommits(ce) // before a record is written, which writes the list too
	if ce != nil {
		epoch, length := ce.epochManager.CurrentEpoch(), ce.epochManager.epochLength
		if epoch > 0 && length > 0 {
			if epoch > (math.MaxUint64-1)/length {
				return fmt.Errorf("persisted epoch boundary overflows view")
			}
			if boundary := epoch*length + 1; state.View < boundary {
				state.View = boundary
			}
		}
	}

	if err := s.raiseCP1StartView(state); err != nil {
		return err
	}

	log.Info("hotstuff: recovering persisted state",
		"view", state.View, "timeouts", state.ConsecutiveTimeouts,
		"lockedQCView", state.LockedQC.View, "committedQCView", state.LastCommittedQC.View,
		"lastVotedView", state.LastVotedView, "lastCommitVotedView", state.LastCommitVotedView,
		"highestTimeoutView", state.HighestTimeoutView, "sealReservedView", state.SealReservedView)

	// The lock about to be installed must cover the journalled commit vote
	// (restart_lock_guard.go); a lowered lock would let the view-only vote
	// rule accept a sibling of a block this node helped commit.
	if err := checkRestoredLockCoversCommitVote(state); err != nil && !s.restartLockGuardOff {
		log.Error("hotstuff: persisted lock does not cover the journalled commit vote; refusing to start",
			"lockedQCView", state.LockedQC.View, "lockedQCHash", state.LockedQC.BlockHash,
			"lastCommitVotedView", state.LastCommitVotedView, "lastCommitVotedHash", state.LastCommitVotedHash)
		return err
	}

	// The engine was already created by adapter.New(). Reinitialize it with
	// the recovered state whenever a journal exists, whatever its view: a
	// fresh engine is at view 1, and a journal at view 1 (a commit vote in
	// view 1 journals LockedQC = PrepareQC(1)) must still restore the lock,
	// the last committed QC and c. Without a journal only a raised start
	// view (epoch boundary, CP1) is applied. RestoreState never moves the
	// view backwards nor lowers the lock or the committed QC.
	if ce == nil {
		return nil
	}
	// AM48 1.5b / AM50: the restart view, the re-check of L above the view
	// and of C (at any view when its set is known exactly, review finding
	// C), the unverified-at-restore marks. Journalled before anything is
	// applied, and nothing is signed before the engine runs.
	plan, err := ce.PlanRestart(state)
	if err != nil {
		if errors.Is(err, ErrRestoreLockFailed) &&
			restoreMarkNames(state.UnverifiedLockView, state.UnverifiedLockHash, &state.LockedQC) {
			// A lock marked at an earlier restart failed its authoritative
			// check now: make the failure durable (AM50 item 3).
			if werr := WriteRestoreFailureMarker(s.engine.DataDir(), err.Error()); werr != nil {
				log.Error("hotstuff: AM50 failure marker could not be written; the next start will NOT refuse", "err", werr)
			}
		}
		return err
	}
	if unsigned && ce.profile1SetSafe() != nil && ce.isMember() {
		if err := s.abstainUnsigned(state); err != nil {
			return err
		}
	}
	if err := s.journalRestartPlan(state, plan); err != nil {
		return fmt.Errorf("journal the restart entry (AM48 1.5b): %w", err)
	}
	currentView := ce.CurrentView()
	if !noJournal || state.View > currentView {
		ce.RestoreState(state.View, state.LockedQC, committedQCToInstall(state, plan), state.ConsecutiveTimeouts)
		log.Info("hotstuff: engine restored to persisted state", "view", state.View)
	}
	ce.ApplyRestartPlan(plan)

	// Vote commitments are restored UNCONDITIONALLY — including when the
	// persisted view was not ahead. They are the double-vote guard: skipping
	// them would let this node cast a second, conflicting vote in a view it
	// already voted in before the restart, which its own equivocation detector
	// treats as a slashable offence.
	ce.RestoreVoteCommitments(state.LastVotedView, state.LastVotedHash,
		state.LastCommitVotedView, state.LastCommitVotedHash)
	// Profile 1: the view of the last block released at the push gate; no
	// other block is sealed or pushed for it.
	ce.RestoreSealReservation(state.SealReservedView, state.SealReservedHash)
	// E7a: likewise unconditional -- no vote in a view this node timed out in.
	ce.RestoreHighestTimeoutView(state.HighestTimeoutView)
	// V14-1: the TC or JC this node entered its last views by.
	// A journalled entry certificate that does not verify is dropped: not
	// held, not counted in E of the start rule, and removed from the
	// record(s) on disk, which the monotonic merge would otherwise keep.
	tcDropped, jcDropped := ce.RestoreEntryCertificates(state.EntryTC, state.EntryJC)
	qcDropped := ce.RestoreEntryQC(state.EntryQC)
	undecidedDropped := ce.restoreUndecidedCommit(state.UndecidedCommit)
	ce.noteKeptCommits()
	if tcDropped || jcDropped || qcDropped || undecidedDropped {
		if tcDropped {
			state.EntryTC = nil
		}
		if jcDropped {
			state.EntryJC = nil
		}
		if qcDropped {
			state.EntryQC = nil
		}
		if undecidedDropped {
			state.UndecidedCommit = nil
		}
		if err := s.dropUnverifiedEntryCertificates(ce); err != nil {
			return fmt.Errorf("drop unverified entry certificates: %w", err)
		}
	}
	if err := s.applyVoteFloor(ce, state, noJournal); err != nil {
		return err
	}

	if s.reportPersistedStateDivergence(state) == persistedStateConsistent {
		// The committed block is canonical here; if it is also applied (on
		// the applied-marker lineage — canonical alone is not execution: a
		// commit canonicalizes a block it has not executed) it counts as
		// imported: a proposal justified by its QC (every proposal after a
		// cold restart of the whole validator set, when nothing newer is
		// imported) can be voted on. Without this the deferred vote waits
		// for an import of the justify block that never comes, and a fleet
		// restarted together from its committed head never commits again.
		if parent, ok := s.appliedOnRecovery(state.LastCommittedQC.BlockHash, true); ok {
			ce.MarkImportedOnRecovery(state.LastCommittedQC.BlockHash, parent)
		}
	}
	// The same holds one step up: a whole set restarted locked on a block
	// above the committed head (a durable lock, see persistableLock) gets
	// proposals justified by that lock, and nothing re-imports a block that
	// is already applied. Matched by hash on the applied lineage, never by
	// height.
	if lock := state.LockedQC.BlockHash; lock != (types.Hash{}) && lock != state.LastCommittedQC.BlockHash {
		if parent, ok := s.appliedOnRecovery(lock, false); ok {
			ce.MarkImportedOnRecovery(lock, parent)
		}
	}
	// And for a committed block that is applied but not placed yet: one above
	// the canonical head, or an undecided commit whose write finished before
	// the stop. Nothing announces an applied block again.
	// Without an applied marker appliedOnRecovery says yes to any stored
	// header; a lock on disk was durable here, an undecided block need not be.
	if qc, unplaced := ce.UndecidedCommit(); unplaced && s.appliedMarkerPresent() {
		if parent, ok := s.appliedOnRecovery(qc.BlockHash, false); ok {
			ce.MarkImportedOnRecovery(qc.BlockHash, parent)
		}
	}
	// Last, as the applied head: a block written before the stop whose
	// certificate this member never saw.
	if s.durableCommitVote() {
		ce.MarkAppliedHeadOnRecovery(s.appliedHeadBlock())
	}
	// Ruling 52: a restored entry certificate whose block is not applied here
	// is not sent until it is.
	marker := s.appliedMarkerPresent()
	ce.WithholdRestoredCertificates(func(hash types.Hash) (types.Hash, bool) {
		if !marker {
			return types.Hash{}, false
		}
		if parent, ok := s.appliedOnRecovery(hash, false); ok {
			return parent, true
		}
		return s.belowCommittedOnRecovery(hash, state.LastCommittedQC.BlockHash)
	})
	logV14StartRule(ce, state, noJournal)

	return nil
}

// belowCommittedOnRecovery reports whether block hash is canonical below the
// applied committed block: a certificate can be older than the lineage that
// appliedOnRecovery walks.
func (s *Service) belowCommittedOnRecovery(hash, committed types.Hash) (parent types.Hash, ok bool) {
	if _, applied := s.appliedOnRecovery(committed, false); !applied {
		return types.Hash{}, false
	}
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		number, head := rawdb.ReadHeaderNumber(tx, hash), rawdb.ReadHeaderNumber(tx, committed)
		if number == nil || head == nil || *number >= *head {
			return nil
		}
		for _, x := range []struct {
			number uint64
			hash   types.Hash
		}{{*number, hash}, {*head, committed}} {
			if canonical, err := rawdb.ReadCanonicalHash(tx, x.number); err != nil || canonical != x.hash {
				return err
			}
		}
		if hdr := rawdb.ReadHeader(tx, hash, *number); hdr != nil {
			parent, ok = hdr.ParentHash, true
		}
		return nil
	})
	return parent, ok
}

// journalRestartPlan applies plan to state and, when it changes the
// record (a higher restart view, a new or re-checked AM50 mark), journals
// the restart entry in chaindata and in the independent vote store (when
// open) before the engine is restored: the entry is journalled first and
// nothing is signed (AM50 item 2). c resets only when L or C set the view
// (AM48 1.6); a watermark keeps it.
func (s *Service) journalRestartPlan(state *ConsensusState, plan restartPlan) error {
	changed := false
	if plan.view > state.View {
		log.Info("hotstuff: AM48 1.5b restart view above the persisted view", "persistedView", state.View,
			"restartView", plan.view, "source", plan.source, "lockedQCView", state.LockedQC.View,
			"committedQCView", state.LastCommittedQC.View, "lastVotedView", state.LastVotedView,
			"lastCommitVotedView", state.LastCommitVotedView, "highestTimeoutView", state.HighestTimeoutView,
			"resetTimeouts", plan.resetTimeouts)
		state.View = plan.view
		if plan.resetTimeouts {
			state.ConsecutiveTimeouts = 0
		}
		changed = true
	}
	if plan.lockFromCommitted && !sameQC(&state.LockedQC, &state.LastCommittedQC) {
		// Review R3 / C+E ruling (b): the lock is set to the verified
		// committed QC (raised, or replaced at the same view) and
		// journalled before the engine is restored with it.
		state.LockedQC = state.LastCommittedQC.Clone()
		changed = true
	}
	if m := plan.lockMark; m.isSet() && (state.UnverifiedLockView != m.view || state.UnverifiedLockHash != m.hash) {
		state.UnverifiedLockView, state.UnverifiedLockHash = m.view, m.hash
		changed = true
	}
	if m := plan.commitMark; m.isSet() && !m.failed && (state.UnverifiedCommitView != m.view || state.UnverifiedCommitHash != m.hash) {
		state.UnverifiedCommitView, state.UnverifiedCommitHash = m.view, m.hash
		changed = true
	}
	if m := plan.commitMark; m.failed && (state.FailedCommitView != m.view || state.FailedCommitHash != m.hash) {
		state.FailedCommitView, state.FailedCommitHash = m.view, m.hash
		changed = true
	}
	if !changed || s.db == nil {
		return nil
	}
	// The merge check lets a lock replaced at the same view (ruling (b))
	// displace the stored one: mergeLockedQC keeps the lock that is the
	// verified committed QC.
	var check committedQCCheck
	if ce := s.engine.Engine(); ce != nil {
		check = ce.committedQCMergeCheck
	}
	write := func(tx kv.RwTx) error { return saveConsensusStateChecked(tx, state, check) }
	if s.voteDB != nil {
		if err := s.voteDB.Update(s.ctx, write); err != nil {
			return err
		}
	}
	return s.db.Update(s.ctx, write)
}

// restoreFailureSink is the engine's AM50 failure sink: it halts outbound
// consensus traffic, writes the durable failure marker and stops the
// service. Called on the engine goroutine with the engine lock held.
func (s *Service) restoreFailureSink(reason string) error {
	s.restoreHalted.Store(true)
	err := WriteRestoreFailureMarker(s.engine.DataDir(), reason)
	if s.cancel != nil {
		s.cancel()
	}
	if err != nil {
		// Review F6: without the marker the next start might re-mark the
		// lock instead of refusing (the exact set may have been known only
		// in memory). Keep the process down instead: exit non-zero now.
		log.Error("hotstuff: AM50 failure marker could not be written; exiting so this node does not restart "+
			"into the same state unrefused", "datadir", s.engine.DataDir(), "err", err)
		restoreFatalExit(restoreFatalExitCode)
	}
	return err
}

// appliedMarkerPresent reports whether the store names an applied head.
func (s *Service) appliedMarkerPresent() bool {
	present := false
	err := s.db.View(s.ctx, func(tx kv.Tx) (err error) {
		_, _, present, err = rawdb.ReadQMDBApplied(tx)
		return err
	})
	return err == nil && present
}

// appliedHeadBlock returns the block of the applied marker, zero when it cannot
// be read.
func (s *Service) appliedHeadBlock() (head appliedMark) {
	if s.db == nil {
		return head
	}
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		number, hash, present, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !present {
			return err
		}
		if hdr := rawdb.ReadHeader(tx, types.Hash(hash), number); hdr != nil {
			head = appliedMark{number: number, hash: hash, parent: hdr.ParentHash}
		}
		return nil
	}); err != nil {
		log.Debug("hotstuff: applied marker not read", "err", err)
	}
	return head
}

// restoreFatalExitCode is the process exit status after a runtime AM50
// latch whose failure marker could not be written (review F6).
const restoreFatalExitCode = 70

// restoreFatalExit ends the process; a variable so tests can observe it.
var restoreFatalExit = os.Exit

// appliedOnRecovery reports whether the block hash is executed locally: it
// lies on the lineage of the QMDB applied marker (compared by hash at every
// height, like BlockChain.HasAppliedBlock), and returns its parent. Without
// a marker (non-QMDB chains) a stored header counts. A block deeper than the
// recent window below the marker is decided by canonicalFallback: the caller
// passes true only for a block it already found canonical.
func (s *Service) appliedOnRecovery(hash types.Hash, canonicalFallback bool) (types.Hash, bool) {
	var (
		parent  types.Hash
		applied bool
	)
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		number := rawdb.ReadHeaderNumber(tx, hash)
		if number == nil {
			return nil
		}
		hdr := rawdb.ReadHeader(tx, hash, *number)
		if hdr == nil {
			return nil
		}
		parent = hdr.ParentHash
		an, ah, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil {
			return nil
		}
		if !ok {
			applied = true
			return nil
		}
		if *number+appliedLineageWindow <= an {
			applied = canonicalFallback // deeper than the walk window
			return nil
		}
		applied = onAppliedLineage(tx, hash, *number, an, types.Hash(ah))
		return nil
	})
	return parent, applied
}

// appliedLineageWindow bounds onAppliedLineage's walk, like the recent undo
// window BlockChain.HasAppliedBlock walks.
const appliedLineageWindow = 256

// onAppliedLineage reports whether block hash at number lies on the lineage
// of the applied marker (appliedNum, appliedHash): the marker's ancestor at
// that height has that hash. Compared by hash, never by height. False above
// the marker or deeper than appliedLineageWindow below it.
func onAppliedLineage(tx kv.Tx, hash types.Hash, number, appliedNum uint64, appliedHash types.Hash) bool {
	if number > appliedNum {
		return false
	}
	cur, curN := appliedHash, appliedNum
	for curN > number && appliedNum-curN < appliedLineageWindow {
		h := rawdb.ReadHeader(tx, cur, curN)
		if h == nil || h.Number == nil || h.Number.Uint64() != curN || h.Hash() != cur {
			return false
		}
		cur, curN = h.ParentHash, curN-1
	}
	return curN == number && cur == hash
}

// persistedStateStatus classifies the recovered consensus state against the
// locally applied chain.
type persistedStateStatus uint8

const (
	persistedStateUncheckable  persistedStateStatus = iota // no store, genesis QC, or read failure
	persistedStateConsistent                               // committed QC block is canonical locally
	persistedStateBlockUnknown                             // committed QC names a block we do not have yet
	persistedStateDiverged                                 // committed QC names a block that is NOT canonical here
	persistedStateAhead                                    // committed QC names a stored block above the canonical head
)

// reportPersistedStateDivergence checks the recovered consensus state against
// the locally applied chain and reports a mismatch LOUDLY.
//
// A persisted LastCommittedQC naming a block that is not on this node's
// canonical chain is the signature of the wedge that took the whole fleet down:
// consensus resumes locked on a branch the node never applied, every
// block-production attempt then fails AlignAppliedBranch with "would revert
// committed block", and the only symptom used to be a miner runLoop error while
// the consensus layer said nothing at all. Read-only and best effort — it never
// changes state, because silently rewriting a safety lock is far more dangerous
// than a stalled node.
func (s *Service) reportPersistedStateDivergence(state *ConsensusState) persistedStateStatus {
	if s.db == nil || state == nil {
		return persistedStateUncheckable
	}
	hash := state.LastCommittedQC.BlockHash
	if hash == (types.Hash{}) {
		return persistedStateUncheckable // genesis QC: nothing to compare against
	}

	var (
		known       bool
		number      uint64
		canonical   types.Hash
		canonHeight uint64
	)
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		if hdr, err := rawdb.ReadHeaderByHash(tx, hash); err == nil && hdr != nil && hdr.Number != nil {
			known, number = true, hdr.Number.Uint64()
		}
		if cur := rawdb.ReadCurrentHeader(tx); cur != nil && cur.Number != nil {
			canonHeight = cur.Number.Uint64()
		}
		if known {
			c, err := rawdb.ReadCanonicalHash(tx, number)
			if err != nil {
				return err
			}
			canonical = c
		}
		return nil
	}); err != nil {
		log.Warn("hotstuff: could not cross-check persisted state against local chain", "err", err)
		return persistedStateUncheckable
	}

	switch {
	case !known:
		// The block may still arrive by sync, so this alone is not fatal.
		log.Warn("hotstuff: persisted committed QC names a block this node does not have",
			"blockHash", hash, "qcView", state.LastCommittedQC.View, "localHead", canonHeight)
		return persistedStateBlockUnknown
	case canonical == (types.Hash{}) && number > canonHeight:
		// Stored but above the canonical head, so no canonical row exists at
		// its height to disagree with: the commit ran (or was persisted, see
		// the OutputBlockCommitted fallback) before this node could
		// canonicalize it, or startup trimmed canonical back to the applied
		// marker. Not a divergence — a different block at that height would
		// be — and the reset advice below would throw away a valid lock. The
		// commit canonicalizes once the block applies or a later header QC
		// carries it.
		log.Warn("hotstuff: persisted committed QC names a block above the canonical head",
			"blockHash", hash, "height", number, "qcView", state.LastCommittedQC.View, "localHead", canonHeight)
		return persistedStateAhead
	case canonical != hash:
		log.Error("hotstuff: PERSISTED CONSENSUS STATE HAS DIVERGED FROM THE APPLIED CHAIN — "+
			"the last committed QC names a block that is not canonical locally. Consensus will "+
			"resume locked on a branch this node never applied, block production will fail with "+
			"'would revert committed block', and the node will stop producing until this is "+
			"resolved. "+consensus.ForkedMemberAction,
			"committedQCBlock", hash, "committedQCView", state.LastCommittedQC.View,
			"heightOfThatBlock", number, "canonicalAtThatHeight", canonical,
			"localHead", canonHeight, "lockedQCBlock", state.LockedQC.BlockHash,
			"lockedQCView", state.LockedQC.View)
		metricPersistedStateDiverged.Inc()
		return persistedStateDiverged
	default:
		log.Info("hotstuff: persisted consensus state agrees with the applied chain",
			"committedQCBlock", hash, "height", number, "localHead", canonHeight)
		return persistedStateConsistent
	}
}

// rawSSZMarshaler wraps raw bytes to implement the ssz.Marshaler/Unmarshaler interfaces
// needed by the encoder.NetworkEncoding for gossip compression (snappy).
type rawSSZMarshaler struct {
	data []byte
}

func (r *rawSSZMarshaler) MarshalSSZ() ([]byte, error) {
	return r.data, nil
}

func (r *rawSSZMarshaler) MarshalSSZTo(buf []byte) ([]byte, error) {
	return append(buf, r.data...), nil
}

func (r *rawSSZMarshaler) SizeSSZ() int {
	return len(r.data)
}

func (r *rawSSZMarshaler) UnmarshalSSZ(buf []byte) error {
	r.data = make([]byte, len(buf))
	copy(r.data, buf)
	return nil
}

// serviceSender adapts P2PDirectSender to the Rotor DirectSender interface.
type serviceSender struct {
	sender P2PDirectSender
}

func (ss *serviceSender) SendRawDirect(ctx context.Context, data []byte, topic string, pid peer.ID) error {
	return ss.sender.SendRawBytes(ctx, data, topic, pid)
}

// setupRotorStreamHandler registers the inbound RPC handler for Rotor relay
// messages. When a relay node receives a proposal from the leader, it processes
// it and forwards to its assigned targets.
func (s *Service) setupRotorStreamHandler() {
	sender, ok := s.p2p.(P2PDirectSender)
	if !ok {
		log.Debug("hotstuff: P2P does not support direct send, Rotor relay handler not registered")
		return
	}

	sender.SetStreamHandler(s.rpcTopic, func(data []byte, from peer.ID) {
		s.handleRotorStream(sender, data, from)
	})

	log.Info("hotstuff: Rotor relay stream handler registered", "topic", s.rpcTopic)
}

// handleRotorStream handles one inbound Rotor relay message: it is
// processed as if received via gossip and, when this node relays for the
// current view, forwarded to its assigned targets -- unless it failed the
// stateless AM36 item 5 check (a proposal whose justify QC is not below its
// view), which no honest receiver would accept either.
func (s *Service) handleRotorStream(sender P2PDirectSender, data []byte, from peer.ID) {
	// S17: t_rx, the earliest point these bytes are in this process on
	// the Rotor path. The underlying libp2p stream read completed just
	// before this handler was invoked (internal/node/hotstuff_p2p_adapter.go's
	// SetStreamHandler wrapper reads the full body, then calls the handler
	// with it already in memory) -- one goroutine per incoming stream
	// (libp2p's own SetStreamHandler contract), unlike the single serial
	// reader loop the gossip path uses.
	var tRx time.Time
	if contentionDiagEnabled {
		tRx = time.Now()
	}
	// Member gate, before decode: a non-member or an over-budget peer is
	// dropped (neither processed nor relayed).
	if v := s.memberGate.admit(from, time.Now()); v != gateAdmit {
		s.noteGateRefusal(from, v, "rotor")
		if v == gateNonMember {
			s.checkRefusedValidator(from, "rotor", func() (*ConsensusMsg, error) {
				msg, _, err := s.decodeConsensusWire(s.p2p.Encoding(), data)
				return msg, err
			})
		}
		return
	}
	s.probeDecode("rotor")
	if ce := s.consensusEngine(); ce != nil && ce.p1SetHint.Load() != nil {
		if !s.directStreamMessage(ce, data, from, tRx) {
			return // false, late or known already: not relayed either
		}
	} else if err := s.processGossipMessage(data, s.p2p.Encoding(), from, tRx, "rotor"); errors.Is(err, errConsensusField) {
		return // dropped by the stateless check: not relayed either
	}

	// If we are a relay for the current view, forward to our assigned targets.
	if s.rotor == nil || !s.rotor.Enabled() {
		return
	}

	ce := s.engine.Engine()
	if ce == nil {
		return
	}

	view := ce.CurrentView()
	vs := ce.CurrentValidatorSet()
	leader := ce.LeaderForView(view, vs)
	myIndex := ce.MyIndex()

	if s.rotor.IsRelay(view, vs, leader, myIndex) {
		ds := &serviceSender{sender: sender}
		s.rotor.ForwardToTargets(s.ctx, view, vs, leader, myIndex,
			ds, s.rpcTopic, data)
	}
}

// directStreamMessage takes one consensus message of a direct stream through
// the checks a gossip message passes (profile 1), at the cost of the same
// budget, and gives it to the engine. It reports whether these bytes were
// checked, found good and new; only then may they be sent on. A message
// refused because its peer's line is full can still come by gossip.
func (s *Service) directStreamMessage(ce *ConsensusEngine, data []byte, from peer.ID, rxAt time.Time) bool {
	judged, on := true, s.arrived.add(arrival{from: from, via: viaDirect, data: data})
	defer func() {
		if judged {
			on.done()
		} else {
			on.stays()
		}
	}()
	msg, stage, err := s.decodeConsensusWire(s.p2p.Encoding(), data)
	if err != nil {
		s.noteDecodeFailure(stage, "rotor", err)
		return false
	}
	if err := checkConsensusMsgFields(msg, ce.p1SetHint.Load()); err != nil {
		s.noteDecodeFailure("fields", "rotor", err)
		return false
	}
	if err := checkConsensusMsgJustify(msg); err != nil {
		s.noteDecodeFailure("fields", "rotor", err)
		return false
	}
	tooLate := classifyGossipAge(msg, ViewNumber(ce.viewHint.Load())) == gossipTooLate && !s.showsMore(ce, msg)
	if tooLate && !s.namesSelf(msg) {
		return false
	}
	if s.checkCost.full(from) {
		judged = false
		return false
	}
	leave, ok := s.checkCost.enter(s.ctx, from)
	if !ok {
		judged = false
		return false // the node stops
	}
	give, err := false, s.noteOwnSigned(ce, msg, from)
	if err == nil && !tooLate {
		give, _, err = s.judgeMessage(ce, msg, from, false)
	}
	leave()
	if errors.Is(err, errNotJudged) {
		judged = false
		return false
	}
	if err != nil {
		s.noteDecodeFailure("signature", "rotor", err)
		return false
	}
	if !give {
		return false
	}
	return !errors.Is(s.processConsensusMsg(msg, from, rxAt, rxAt, "rotor"), errConsensusField)
}

// Rotor returns the service's Rotor instance for external configuration.
func (s *Service) Rotor() *Rotor {
	return s.rotor
}

// broadcastBlockData is a placeholder for explicit leader block broadcast.
// Currently the miner already broadcasts sealed blocks via the sync layer's
// block gossip topic (SealedBlock → p2p.Broadcast in blockchain.go).
// This method adds a small delay before sending the Proposal to give the
// block gossip time to propagate to followers.
func (s *Service) broadcastBlockData(_ types.Hash) {
	// The miner's SealedBlock already gossips the block on the standard
	// block topic. We just need the Proposal to arrive slightly after,
	// giving followers time to import. A brief yield is sufficient.
	time.Sleep(50 * time.Millisecond)
}

// NotifyBlockRejected implements sync.BlockImportNotifier: a block that
// failed validation on import withdraws any deferred-execution check
// evidence, so a re-proposal of the same hash is not voted for on the
// strength of a check whose block then failed.
func (s *Service) NotifyBlockRejected(hash types.Hash) {
	if s.engine == nil {
		return
	}
	if ce := s.engine.Engine(); ce != nil {
		if err := ce.ProcessEvent(ConsensusEvent{Type: EventBlockRejected, Hash: hash}); err != nil {
			log.Debug("hotstuff: EventBlockRejected processing failed", "hash", hash, "err", err)
		}
	}
}

// NotifyBlockChecked implements sync.BlockImportNotifier: under deferred
// execution the sync layer verified an arrived block without executing it
// (its header carries this node's result of the parent; its transactions
// are includable), so the engine may vote for it as soon as the parent is
// imported.
func (s *Service) NotifyBlockChecked(hash types.Hash, parent types.Hash) {
	if ce := s.engine.Engine(); ce != nil {
		if err := ce.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: hash, ParentHash: parent}); err != nil {
			log.Debug("hotstuff: EventBlockChecked processing failed", "hash", hash, "err", err)
		}
	}
}

// NotifyBlockHeaderKnown implements sync.BlockImportNotifier (S31,
// docs/QS_BLOCK_TIME_BUDGET.md 6dg/6dh): the block-push receive path has
// decoded this block's header, well before CheckDeferredBlock's own
// per-transaction check (or even the rest of the body) has been processed.
// extendsJustify only ever reads the parent hash, so a two-phase Round 1
// prepare vote may fire on this alone; Round 2's own execution guarantee is
// untouched.
func (s *Service) NotifyBlockHeaderKnown(hash types.Hash, parent types.Hash, number uint64) {
	if ce := s.engine.Engine(); ce != nil {
		if err := ce.ProcessEvent(ConsensusEvent{Type: EventBlockHeaderKnown, Hash: hash, ParentHash: parent, Number: number}); err != nil {
			log.Debug("hotstuff: EventBlockHeaderKnown processing failed", "hash", hash, "err", err)
		}
	}
}

// NotifyBlockImported implements sync.BlockImportNotifier.
// Called by the sync layer after a gossip block is successfully imported.
// Matches against pending execution requests and notifies the engine.
func (s *Service) NotifyBlockImported(hash types.Hash, txHash types.Hash) {
	s.notifyBlockImported(hash, txHash, true)
}

// NotifyBlockImportedLeaveCanonical is NotifyBlockImported without the
// canonical advance from the block's header-embedded CommitQC: range
// catch-up (--sync.catchup-coalesce-commit) delivers it for every block of a
// run of durable notices but the newest, whose notice canonicalizes the run
// in one transaction (the walk makes its committed ancestors canonical and
// indexes them). Everything else a notice does -- pending commits and
// production, the engine's import event, epochs and reconfiguration -- runs
// for every block, in order.
func (s *Service) NotifyBlockImportedLeaveCanonical(hash types.Hash, txHash types.Hash) {
	s.notifyBlockImported(hash, txHash, false)
}

func (s *Service) notifyBlockImported(hash types.Hash, txHash types.Hash, canonicalize bool) {
	// Import notifications are execution retry opportunities for a committed
	// block. A successful applied probe clears the production guard; a body-only
	// or future-queued notification counts as another failed observation.
	s.pendingMu.Lock()
	trackExecution := s.unexecutedCommitHash == hash && hash != (types.Hash{})
	s.pendingMu.Unlock()
	if trackExecution {
		s.observeCommittedExecution(hash, false)
	}

	s.pendingMu.Lock()
	delete(s.pendingExecutions, hash) // clear if present; no longer used to gate
	s.pendingMu.Unlock()

	// A commit that was deferred because this block hadn't arrived: finish it
	// now, so the canonical marker and head advance on every node, not just the
	// ones that held the block at commit time.
	s.retryPendingCommitsAt(hash, time.Now())

	// Best-effort parent lookup for the engine's extends-check (vote must only
	// certify a block that extends its proposal's JustifyQC block). Zero when
	// unavailable — the check fails open.
	var parentHash types.Hash
	var headerExtra []byte
	var blockNum uint64
	haveHeader := false
	if s.db != nil {
		_ = s.db.View(s.ctx, func(tx kv.Tx) error {
			if hdr, herr := rawdb.ReadHeaderByHash(tx, hash); herr == nil && hdr != nil {
				parentHash = hdr.ParentHash
				headerExtra = hdr.Extra
				blockNum = hdr.Number.Uint64()
				haveHeader = true
			}
			return nil
		})
	}
	// Applied-evidence gate: the engine treats EventBlockImported as "this
	// node EXECUTED the block", and the import-gated vote certifies exactly
	// that. Callers historically fired it on body arrival or a nil insert
	// error — a future-queued block returns nil too — which let six
	// validators vote a forked leader's inexecutable block into a CommitQC
	// and wedge the whole network's committed head. No applied state, no
	// engine notification; the dedup set is NOT stamped, so the notify that
	// arrives after the block really executes still passes.
	if !haveHeader {
		return
	}
	if bf, ok := s.blockFetcher.(interface {
		BlockApplied(types.Hash, uint64) bool
	}); ok && !bf.BlockApplied(hash, blockNum) {
		log.Debug("hotstuff: import notification withheld (block not applied)",
			"hash", hash, "number", blockNum)
		return
	}
	// Persistence may have finished after the view's initial leader gate. Do
	// this before vote dedup: NotifyBlockExecuted can have certified execution
	// while the parent was still unavailable to the miner's read transaction.
	select {
	case s.productionRetry <- struct{}{}:
	default:
	}

	// Dedup the engine notification: skip if we already notified this hash.
	// The engine keeps its own imported-block memory across views, so one
	// notify per hash is enough to let the import-gated prepare vote fire;
	// re-notifying on every re-gossip only spins the engine mutex and starves
	// the vote path.
	s.pendingMu.Lock()
	alreadyNotified := false
	durableUpgrade := false
	if _, ok := s.notifiedImports[hash]; ok {
		alreadyNotified = true
		if _, early := s.notifiedEarly[hash]; early {
			delete(s.notifiedEarly, hash)
			durableUpgrade = true
		}
	} else {
		s.notifiedImports[hash] = struct{}{}
		s.notifiedFIFO = append(s.notifiedFIFO, hash)
		s.evictNotifiedLocked()
	}
	s.pendingMu.Unlock()

	// AM35 (profile 1): the early executed notice already told the engine
	// this block executed; this call, past the applied-state probe on
	// committed chaindata, is the durable notice. Deliver only that — the
	// header-QC canonicalization and reconfig steps below already ran on the
	// early notice.
	if durableUpgrade {
		if ce := s.engine.Engine(); ce != nil {
			if s.deliverDurableImport(ce, ConsensusEvent{
				Type:       EventBlockImported,
				Hash:       hash,
				TxRootHash: txHash,
				ParentHash: parentHash,
			}) {
				s.notifyBlockImported(hash, txHash, canonicalize)
			}
		}
		return
	}

	// Notify the engine once per hash (dedup above). Do NOT gate on
	// pendingExecutions, which advanceToView clears every view. With import-gated
	// voting, the engine's onBlockImported decides (via pendingProposals) whether
	// this import unblocks the current view's deferred prepare vote. A re-gossiped
	// already-notified block carries no new information for the engine — the
	// engine retains imported-block memory across views — so re-notifying only
	// spins the engine mutex.
	if alreadyNotified {
		return
	}
	// Catch-up canonicalization: the imported block's extra carries the leader's
	// latest CommitQC — the network's transferable, BLS-verifiable proof that the
	// QC's target block is committed. Live commits flow through
	// OutputBlockCommitted, but a node importing HISTORICAL blocks (range
	// catch-up, future-queue drain) sees views that are long gone, so this is its
	// only legitimate way to advance the canonical head — import-time fork choice
	// is disabled on leader-driven chains (canonical is commit-authority-only).
	if canonicalize {
		s.maybeCommitFromHeaderQC(headerExtra)
	}
	if ce := s.engine.Engine(); ce != nil {
		// Observer/removed-node reconfig commit MUST run BEFORE processing the
		// imported block. Such a node produces no commits, so its reconfigMgr never
		// sees OutputBlockCommitted (which drives MarkCommitted for active
		// validators); importing a committed block is its evidence that consensus
		// progressed past the pending change. ProcessEvent(EventBlockImported) below
		// may cross an epoch boundary and try to apply the pending reconfig, which
		// requires IsCommitted already true — marking AFTER would always miss the
		// boundary-crossing import and delay activation by a full epoch, leaving the
		// node a phantom member (counted by the active set but not participating).
		if ce.IsRemoved() {
			if rm := ce.ReconfigManager(); rm != nil && rm.HasPendingChanges() {
				rm.MarkCommitted()
			}
		}
		if s.deliverDurableImport(ce, ConsensusEvent{
			Type:       EventBlockImported,
			Hash:       hash,
			TxRootHash: txHash,
			ParentHash: parentHash,
		}) {
			s.notifyBlockImported(hash, txHash, canonicalize)
		}
	}
}

// NotifyBlockExecuted is the EARLY vote path: the blockchain calls it the
// moment a block's execution and state-root validation succeed — BEFORE the
// block is persisted. The import-gated vote certifies "this node executed and
// validated the block", and at this call site that is true by construction
// (same call stack, err==nil), which is STRONGER evidence than the
// BlockApplied database probe NotifyBlockImported must rely on for
// notifications of unknown provenance. Persistence (~150-250ms of MDBX commit
// on a saturated block) then overlaps the vote round instead of preceding it.
//
// The header fields are passed in rather than read from the DB because the
// header is not written yet. Deduplication is shared with
// NotifyBlockImported, so whichever notification arrives second is a no-op;
// a crash between the vote and the persist costs this node a re-import on
// restart and nothing else — HotStuff quorum safety never depended on a
// voter's local durability (it tolerates f arbitrary faults).
//
// Profile 1 (AM35): liveness does. A commit QC must name a block that at
// least q members hold durably, or a whole-set crash can leave a committed
// block nobody can serve. There this notice is marked PrePersist: it still
// releases the prepare vote (R1), but the commit vote (R2) waits for the
// post-persist NotifyBlockImported, which the dedup lets through once more
// for exactly that purpose (notifiedEarly).
func (s *Service) NotifyBlockExecuted(hash, txHash, parentHash types.Hash, number uint64, extra []byte) {
	durableCommitVote := s.durableCommitVote()
	s.pendingMu.Lock()
	if _, ok := s.notifiedImports[hash]; ok {
		// Profile 1 (Round-1 execution gate): this hook runs on its own
		// goroutine and can lose the race to the post-write import notice.
		// That notice proves the block applied, not that this node executed
		// it, so the executed record is still delivered. An already imported
		// block is not re-marked by PrePersist (rememberImportedAt); one that
		// is not gets the durable upgrade armed, as on the first notice.
		if durableCommitVote {
			if s.notifiedEarly == nil {
				s.notifiedEarly = make(map[types.Hash]struct{})
			}
			s.notifiedEarly[hash] = struct{}{}
		}
		s.pendingMu.Unlock()
		if durableCommitVote {
			if ce := s.engine.Engine(); ce != nil {
				if err := ce.ProcessEvent(ConsensusEvent{
					Type: EventBlockImported, Hash: hash, TxRootHash: txHash, ParentHash: parentHash,
					PrePersist: true, Executed: true,
				}); err != nil {
					log.Debug("hotstuff: EventBlockImported (late executed) processing failed", "hash", hash, "err", err)
				}
			}
		}
		return
	}
	s.notifiedImports[hash] = struct{}{}
	s.notifiedFIFO = append(s.notifiedFIFO, hash)
	if durableCommitVote {
		if s.notifiedEarly == nil {
			s.notifiedEarly = make(map[types.Hash]struct{})
		}
		s.notifiedEarly[hash] = struct{}{}
	}
	s.evictNotifiedLocked()
	s.pendingMu.Unlock()

	s.maybeCommitFromHeaderQC(extra)
	if ce := s.engine.Engine(); ce != nil {
		if ce.IsRemoved() {
			if rm := ce.ReconfigManager(); rm != nil && rm.HasPendingChanges() {
				rm.MarkCommitted()
			}
		}
		if err := ce.ProcessEvent(ConsensusEvent{
			Type:       EventBlockImported,
			Hash:       hash,
			TxRootHash: txHash,
			ParentHash: parentHash,
			PrePersist: true,
			Executed:   true,
		}); err != nil {
			log.Debug("hotstuff: EventBlockImported (early) processing failed", "hash", hash, "err", err)
		}
	}
}

// durableCommitVote reports whether this chain runs AM35: on profile 1 a
// commit vote waits for the block's durable write, so the early executed
// notice must be followed by the post-persist one.
func (s *Service) durableCommitVote() bool {
	return s.engine != nil && s.engine.chainConfig.IsProfile1()
}

// evictNotifiedLocked bounds the notify dedup set. Caller holds pendingMu.
func (s *Service) evictNotifiedLocked() {
	for len(s.notifiedFIFO) > maxNotifiedImports {
		oldest := s.notifiedFIFO[0]
		s.notifiedFIFO = s.notifiedFIFO[1:]
		delete(s.notifiedImports, oldest)
		delete(s.notifiedEarly, oldest)
	}
}

// recheckCommittedHeadWaits re-evaluates the votes the committed-head rule
// holds once this node's committed head advanced (committed_head_rule.go).
// Runs on the output goroutine, never under the engine lock.
func (s *Service) recheckCommittedHeadWaits() {
	if s.engine == nil {
		return
	}
	if ce := s.engine.Engine(); ce != nil {
		ce.RecheckCommittedHeadWaits()
	}
}

// maybeCommitFromHeaderQC advances the canonical chain from the CommitQC a
// just-imported block carries in its header extra (buildHeaderExtra embeds the
// leader's LastCommittedQC into every block). Import-time fork choice is
// disabled on leader-driven chains, so a catching-up node's canonical head can
// only follow commit proofs; the embedded QC is exactly that — a 2f+1
// BLS-verifiable statement that its target block is committed — and needs no
// live view context. Cheap height gate first: signature verification runs only
// when the QC's target is locally known AND ahead of the committed head, so the
// synced steady state pays one header read per import. A QC signed by an older
// validator set (cross-epoch catch-up) fails verification and is skipped —
// fail-closed; such a node converges via live commits once its view syncs.
func (s *Service) maybeCommitFromHeaderQC(extra []byte) {
	if s.blockProducer == nil || s.db == nil || len(extra) == 0 {
		return
	}
	qc, err := ExtractHeaderQC(extra)
	if err != nil || qc == nil || qc.View == 0 || qc.BlockHash == (types.Hash{}) {
		return
	}
	if ce := s.engine.Engine(); ce != nil && ce.takeWhileWaiting(qc, "header") {
		s.recheckCommittedHeadWaits()
	}
	var qcNum *uint64
	var committedHead uint64
	var canonicalAtQC types.Hash
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		qcNum = rawdb.ReadHeaderNumber(tx, qc.BlockHash)
		if hn := rawdb.ReadHeaderNumber(tx, rawdb.ReadHeadBlockHash(tx)); hn != nil {
			committedHead = *hn
		}
		if qcNum != nil && *qcNum <= committedHead {
			canonicalAtQC, _ = rawdb.ReadCanonicalHash(tx, *qcNum)
		}
		return nil
	})
	if qcNum == nil {
		// Its block is not here: nothing to advance yet, but the vote rule learns of it.
		if ce := s.engine.Engine(); ce != nil {
			ce.offerHeaderCommit(qc)
		}
		return
	}
	if *qcNum <= committedHead {
		// Not ahead of the committed head: nothing to advance. A QC naming a
		// DIFFERENT block at a committed height is conflict evidence; it is
		// verified below and the chain refuses it (halt), never skipped
		// silently (safety_halt.go).
		if synclegacy.CommitRewrite.On() || canonicalAtQC == (types.Hash{}) || canonicalAtQC == qc.BlockHash {
			// The row can be left from another chain: the vote rule compares the headers.
			if ce := s.engine.Engine(); ce != nil {
				ce.offerHeaderCommit(qc)
			}
			return
		}
	}
	ce := s.engine.Engine()
	if ce == nil {
		return
	}
	// Canonicalization must follow a COMMIT proof only. The producer embeds
	// LastCommittedQC (commit domain) here, so require the commit domain:
	// VerifyQCAnyDomain would also accept a PrepareQC, and a PrepareQC can
	// form for a block that is later abandoned (leader crash, lower-highQC TC,
	// a conflicting block committing at that height). Accepting one would let a
	// crafted header embedding a stale PrepareQC drive a catching-up node to
	// canonicalize a never-committed block, diverging its canonical head.
	if verr := ce.VerifyCommitQCWithResolvedSet(qc); verr != nil {
		log.Debug("hotstuff: header-QC canonicalize skipped (verify failed)",
			"qcBlock", qc.BlockHash, "qcView", qc.View, "err", verr)
		return
	}
	ce.noteHeaderCommit(qc)
	if s.commitPlace(qc.BlockHash) != nil {
		return
	}
	s.keepPendingCommit(qc.BlockHash, qc.View)
	cerr := s.blockProducer.CommitToCanonical(qc.BlockHash)
	s.pendingCommitTried(qc.BlockHash, cerr)
	if s.handleCommitConflict(cerr, qc.View, qc.BlockHash, "header-qc") {
		// Refused and halted.
	} else if cerr == nil {
		s.dropCoveredCommits()
		s.recheckCommittedHeadWaits()
		log.Info("hotstuff: canonical advanced from header-embedded CommitQC",
			"number", *qcNum, "hash", qc.BlockHash)
	}
}

// maxNotifiedImports bounds the NotifyBlockImported dedup set (see notifiedImports).
// It MUST stay below the engine's MaxImportedBlocks (64): the sync dedup must
// forget a hash BEFORE the engine forgets it, so that if a long-uncommitted
// block is somehow re-proposed after the engine evicted it, the next re-gossip
// re-notifies and re-populates the engine instead of being deduped into a stall.
const maxNotifiedImports = 32

// CatchUpPipelineSplit implements the sync layer's barrier rule for
// pipelined range catch-up: true when b's header must not be verified before
// a's import notice was delivered. The notice of an imported block advances
// the engine's epoch and applies a staged reconfiguration (the serial loop
// verifies the next header only after it), so a and b must not share a
// pipelined call when their views lie in different epochs, while a
// reconfiguration is pending, or when either view cannot be read.
func (s *Service) CatchUpPipelineSplit(a, b block.IHeader) bool {
	if s == nil || s.engine == nil {
		return true
	}
	ce := s.engine.Engine()
	if ce == nil {
		return true
	}
	if rm := ce.ReconfigManager(); rm != nil && rm.HasPendingChanges() {
		return true
	}
	em := ce.EpochManager()
	if em == nil {
		return true
	}
	el := em.EpochLength()
	if el == 0 {
		return false
	}
	va, okA := catchUpHeaderView(a)
	vb, okB := catchUpHeaderView(b)
	if !okA || !okB {
		return true
	}
	return catchUpEpochOf(va, el) != catchUpEpochOf(vb, el)
}

// catchUpHeaderView is the consensus view a header was produced in (the
// genesis: view 0).
func catchUpHeaderView(h block.IHeader) (uint64, bool) {
	hd, ok := h.(*block.Header)
	if !ok || hd == nil || hd.Number == nil {
		return 0, false
	}
	if hd.Number.IsZero() {
		return 0, true
	}
	v, err := ExtractViewFromExtra(hd.Extra)
	if err != nil {
		return 0, false
	}
	return uint64(v), true
}

// catchUpEpochOf numbers epochs the way EpochManager.IsEpochBoundary places
// their first views: views 1+k*epochLength (k >= 1) start epoch k.
func catchUpEpochOf(view, epochLength uint64) uint64 {
	if view <= 1 {
		return 0
	}
	return (view - 1) / epochLength
}

// SetOperatorVoteFloor sets the AM43 rule 7 operator floor
// (--consensus.vote-floor): this key signed nothing above floor. Zero is
// valid (the key never signed). Call before Start, only when the operator
// set the knob.
func (s *Service) SetOperatorVoteFloor(floor uint64) error {
	if !certViewValid(ViewNumber(floor)) {
		return fmt.Errorf("consensus.vote-floor %d is not a valid view", floor)
	}
	f := ViewNumber(floor)
	s.operatorVoteFloor = &f
	return nil
}

// AllowFloorFromReports is --consensus.floor-from-reports: for this start only, a
// profile-1 member without a vote floor may take one from the view reports of the
// others. Call before Start.
func (s *Service) AllowFloorFromReports() {
	log.Warn("hotstuff: --consensus.floor-from-reports: a member without a vote record takes its floor from the view reports of the others in this run. Nothing stores the flag; without it only an operator gives such a floor")
	s.floorFromReports = true
}

// SetFloorEntryMode sets the --consensus.floor-entry prototype switch
// (floor_entry.go). Call before Start.
func (s *Service) SetFloorEntryMode(m FloorEntryMode) { s.floorEntryMode = m }

// applyFloorEntry hands the engine the floor-entry mode and, under
// FloorEntryDirect with an operator floor in this start, enters it
// (EnterOperatorFloor). The entered view and the raised floor are written
// to the main store before anything is signed (seedVoteStore copies them
// into a separate vote store right after recovery). A floor from the
// journal alone, or from V14-1 view reports, never enters: only the
// operator knob does. A start without a consensus record that is not a
// CP1 snapshot start is refused (ErrFloorEntryNoJournal). A record marked as
// abstaining counts as none: it was written by a start without a record.
func (s *Service) applyFloorEntry(ce *ConsensusEngine, noRecord, fromCP1 bool) error {
	ce.SetFloorEntryMode(s.floorEntryMode)
	if s.floorEntryMode != FloorEntryDirect || s.operatorVoteFloor == nil || *s.operatorVoteFloor == 0 {
		return nil
	}
	// A start without a consensus record that is not a CP1 snapshot start
	// (genesis sync, a wiped or foreign datadir) recovers far below the
	// network: the minimum gap would not catch it. Cutover preparation
	// members never start that way (they start from a copy of the source
	// datadir, which carries the record).
	if noRecord && !fromCP1 {
		log.Error("hotstuff: floor entry refused: no consensus record and not a CP1 snapshot start",
			"view", ce.CurrentView(), "F", *s.operatorVoteFloor)
		return fmt.Errorf("%w (F %d)", ErrFloorEntryNoJournal, *s.operatorVoteFloor)
	}
	if _, pending := ce.VoteFloor(); pending {
		return fmt.Errorf("%w (F %d)", ErrFloorEntryAbstaining, *s.operatorVoteFloor)
	}
	from, to, err := ce.EnterOperatorFloor()
	if err != nil {
		return err
	}
	if to == from {
		return nil
	}
	ce.mu.Lock()
	st := ce.snapshotState()
	ce.mu.Unlock()
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
		return fmt.Errorf("journal the floor entry to view %d: %w", to, err)
	}
	return nil
}

// applyVoteFloor sets the AM43 vote floor at recovery: the journalled floor
// (or abstention), raised by the operator floor, never lowered by it; with
// no journal and no operator floor the node abstains. V14-1 signed view reports
// give it VAT(N0) only if this start allows that (AllowFloorFromReports).
// On profile 1 a floor above 0 for a member without a complete record is only
// written down as given; the member abstains until a commit above it
// (abstain.go). The mark is the first write of such a start.
// When no journal existed, the floor state is journalled at once, before
// this node signs anything (AM43 item 4). With a journal, a floor raised
// above the journalled one is written into the record at once too: waiting
// for the next consensus record would lose it in a crash before that, and a
// restart without the flag would sign below it. A failed write fails the
// start.
//
// CP1 section 6: on a datadir initialised from a snapshot bundle, q (the
// bundle's highest verified certificate view) bounds the floor from below:
// an operator floor below VAT(q + 1) refuses the start, and the V14-1 floor
// is never below it. The start log names the floor, q and its source.
func (s *Service) applyVoteFloor(ce *ConsensusEngine, state *ConsensusState, noJournal bool) error {
	var (
		q     uint64
		fromQ bool
	)
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		var err error
		q, fromQ, err = ReadCP1AnchorView(tx)
		return err
	}); err != nil {
		return fmt.Errorf("read the CP1 snapshot anchor view: %w", err)
	}
	if fromQ {
		rule := ce.EnterRule()
		s.viewReportMinFloor = CP1MinFloor(q, rule)
		if s.operatorVoteFloor != nil {
			if err := CheckCP1OperatorFloor(*s.operatorVoteFloor, q, rule); err != nil {
				log.Error("hotstuff: vote floor refused (CP1)", "operatorFloor", *s.operatorVoteFloor, "q", q,
					"minFloor", s.viewReportMinFloor, "source", "operator")
				return err
			}
		}
	}
	noRecord, profile1 := noJournal || state.VoteFloorPending, ce.profile1SetSafe() != nil
	if noRecord && !s.replayStart {
		if err := s.checkOnlyValidator(ce, state, fromQ); err != nil {
			log.Error("hotstuff: start refused, the only validator has no complete vote record", "err", err)
			return err
		}
	}
	heard, waitsAbove := ce.ownHeardAbove()
	if op := s.operatorVoteFloor; op != nil && profile1 && state.VoteFloorPending && waitsAbove {
		err := fmt.Errorf("consensus.vote-floor %d refused: this member heard an own message of view %d that is not in its record and waits for a commit above that view, made by the other members; "+
			"no floor from its operator takes the place of that. Start without the flag", *op, heard)
		log.Error("hotstuff: operator vote floor refused", "err", err)
		return err
	}
	if op := s.operatorVoteFloor; op != nil && profile1 && *op == 0 && state.VoteFloorPending && (state.LeastVoteFloor > 0 || state.showsSignature()) {
		err := fmt.Errorf("consensus.vote-floor 0 refused: the record of this member holds the floor %d, given or collected before, or a signature (vote %d, commit vote %d, Timeout %d, block %d), so it does not say that the key never signed; "+
			"start without the flag, or give a floor above EVERY view this key may have signed. %s", state.LeastVoteFloor, state.LastVotedView, state.LastCommitVotedView, state.HighestTimeoutView, state.SealReservedView, workOutFloor)
		log.Error("hotstuff: operator vote floor refused", "err", err)
		return err
	}
	// The same floor again, or a lower one, says nothing new: nothing was signed
	// since the record took it, however far the member followed the others.
	again := profile1 && s.operatorVoteFloor != nil && state.VoteFloorGiven && !state.VoteFloorBarred && *s.operatorVoteFloor <= state.LeastVoteFloor
	if op := s.operatorVoteFloor; op != nil && profile1 && state.VoteFloorPending && !again {
		least, why := state.LeastVoteFloor, "which this member collected, was given or signed in before"
		if state.VoteFloorBarred {
			why = "which does not count any more because a message was lost after it was given, or because an own message above it was heard"
		}
		if heard > 0 && heard >= least {
			least, why = heard+1, fmt.Sprintf("since an own message of view %d was heard", heard)
		}
		if *op < least {
			err := fmt.Errorf("consensus.vote-floor %d refused: the record of this member holds the floor %d, %s; "+
				"work the floor out again, never below %d. %s", *op, state.LeastVoteFloor, why, least, workOutFloor)
			log.Error("hotstuff: operator vote floor refused", "err", err)
			return err
		}
	}
	if s.operatorVoteFloor != nil && noRecord && !again {
		if err := s.checkFloorAboveStoredBlocks(*s.operatorVoteFloor); err != nil {
			log.Error("hotstuff: operator vote floor refused", "err", err)
			return err
		}
	}
	// An abstaining member can come back to a view by the certificates of the
	// others, and its key may have signed there before the record was lost. The
	// same holds for the view that a recorded certificate leads to: a PrepareQC
	// of the recorded view leads to the next one (rule 5e). View 1 needs no
	// certificate, so it says nothing about the key. Off profile 1 the entry
	// into a view is not journalled at once, so there the recorded view can be
	// behind the one the member reached.
	if op := s.operatorVoteFloor; op != nil && noRecord && !again {
		least := max(state.View, JournalEnter(state, ce.EnterRule()))
		if qc := state.UndecidedCommit; qc != nil {
			least = max(least, qc.View+1)
		}
		if least > 1 && *op < least {
			err := fmt.Errorf("consensus.vote-floor %d refused: this member has no complete vote record, is in view %d, and can enter view %d by the certificates in its record; "+
				"give a floor above EVERY view this key may have signed (view %d is only the least that is possible), "+
				"or start without the flag to go on abstaining. %s", *op, state.View, least, least, workOutFloor)
			log.Error("hotstuff: operator vote floor refused", "err", err)
			return err
		}
	}
	ce.RestoreVoteFloor(state.VoteFloor, state.VoteFloorPending)
	ce.restoreLeastFloor(state.LeastVoteFloor, state.VoteFloorGiven, state.VoteFloorBarred)
	// A start that brings the lock its key needs along with the floor ends the
	// abstention here, before the floor is written down as one that waits.
	if s.replayStart {
		return s.startFromReplayHead(ce, state, *s.operatorVoteFloor)
	}
	if s.operatorVoteFloor != nil {
		op := *s.operatorVoteFloor
		if op == 0 && noJournal {
			log.Warn("hotstuff: vote floor 0 accepted: the operator says that this key never signed anything on this genesis, not even a Timeout. REMOVE --consensus.vote-floor from the start command now: if the datadir is lost later, the same flag would allow a second vote")
		}
		before, _ := ce.VoteFloor()
		if noJournal && profile1 && op > 0 {
			ce.startAbstaining()
		}
		ce.SetOperatorVoteFloor(op)
		if op == 0 && noRecord && profile1 {
			ce.noteFloorZero()
		}
		if after, pending := ce.VoteFloor(); pending && again {
			log.Warn("hotstuff: --consensus.vote-floor has no effect: the record of this member has this floor or a higher one already. The member signs nothing until it holds a commit above that one, made by the other members. Remove the flag",
				"operatorFloor", op, "floor", state.LeastVoteFloor, "view", state.View)
		} else if pending {
			log.Warn("hotstuff: operator vote floor: this member signs nothing until it holds a commit above it, made by the other members",
				"operatorFloor", op, "floor", max(op, state.LeastVoteFloor), "journal", !noJournal)
		} else if !noRecord && profile1 && state.View > op {
			log.Warn("hotstuff: --consensus.vote-floor has no effect: the record of this member has passed it. Remove the flag",
				"operatorFloor", op, "view", state.View, "journalFloor", before)
		} else if !noRecord && profile1 {
			// Start scripts read the floor in force from the line with these words and effectiveFloor.
			text := "hotstuff: operator vote floor: it is not below the view of the record, and binds. "
			if state.VoteFloor >= op {
				text = fmt.Sprintf("hotstuff: operator vote floor: --consensus.vote-floor has no effect: the record holds this floor already; it still binds up to %d. Remove the flag. ", after)
			}
			log.Warn(text+oldCopyIsLost, "operatorFloor", op, "journalFloor", before, "effectiveFloor", after,
				"highestSignedView", state.highestSigned(), "lockedQCView", state.LockedQC.View, "view", state.View)
		} else {
			log.Warn("hotstuff: operator vote floor (AM43 rule 7)", "operatorFloor", op,
				"journalFloor", before, "effectiveFloor", after, "journal", !noJournal)
		}
	}
	if fromQ {
		floor, pending := ce.VoteFloor()
		source := "journal"
		switch {
		case s.operatorVoteFloor != nil:
			source = "operator"
		case pending || noJournal:
			source = "none (pending, abstaining)"
			if s.floorFromReports {
				source = "view-report (pending, abstaining)"
			}
		}
		log.Warn("hotstuff: vote floor at start (CP1 snapshot start)", "floor", floor, "q", q,
			"minFloor", s.viewReportMinFloor, "source", source, "abstaining", pending || (noJournal && s.operatorVoteFloor == nil))
	}
	if err := s.applyFloorEntry(ce, noRecord, fromQ); err != nil {
		return err
	}
	if !noJournal {
		floor, pending := ce.VoteFloor()
		if s.operatorVoteFloor != nil && pending {
			s.warnGivenFloorOnReplay()
			if err := s.journalGivenFloor(*s.operatorVoteFloor, state.VoteFloorBarred); err != nil || !state.VoteFloorBarred {
				return err
			}
			log.Warn("hotstuff: the floor before it did not count any more, because a message was lost or an own message above it was heard; the operator says that this one was worked out again since. REMOVE --consensus.vote-floor from the start command now: a flag that is left in would say it again at every start",
				"operatorFloor", *s.operatorVoteFloor, "formerLeastFloor", state.LeastVoteFloor)
			return nil
		}
		if s.operatorVoteFloor != nil && state.VoteFloorPending {
			return s.endJournalledAbstention(floor, profile1 && *s.operatorVoteFloor == 0)
		}
		if floor <= state.VoteFloor {
			return nil
		}
		// The main store, as below: recovery reads it after merging a
		// separate vote store into it, and seedVoteStore copies the floor
		// there before the vote journal is installed.
		if err := s.db.Update(s.ctx, func(tx kv.RwTx) error { return RaiseJournalledVoteFloor(tx, floor) }); err != nil {
			return fmt.Errorf("journal AM43 vote floor %d: %w", floor, err)
		}
		return nil
	}
	if s.operatorVoteFloor == nil {
		ce.StartNoJournalAbstain()
	}
	ce.mu.Lock()
	st := ce.snapshotState()
	ce.mu.Unlock()
	// The main store; seedVoteStore copies the same snapshot into a separate
	// vote store right after recovery, still before any message is signed.
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
		return fmt.Errorf("journal AM43 vote floor: %w", err)
	}
	return nil
}

// raiseCP1StartView starts the pacemaker of a datadir initialised from a
// snapshot bundle at q + 1, where q is the bundle's anchor QC view. A wiped
// key may have signed anything at or below q before the wipe; starting at
// the engine's default view 1 made it announce that view with a second,
// possibly different Timeout. The AM43 floor is deliberately not part of
// the start view: it bars votes and proposals, not Timeouts, and the
// member's Timeouts for the views between q and its floor are what a
// quorum with one member down needs to leave the live view (mxb3 Q4:
// starting at floor 248 while the set sat in 240 stalled the chain).
// Raising the view before RestoreState keeps every guard restored
// afterwards intact.
func (s *Service) raiseCP1StartView(state *ConsensusState) error {
	var (
		q     uint64
		fromQ bool
	)
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		var err error
		q, fromQ, err = ReadCP1AnchorView(tx)
		return err
	}); err != nil {
		return fmt.Errorf("read the CP1 snapshot anchor view: %w", err)
	}
	if !fromQ || q == math.MaxUint64 {
		return nil
	}
	s.viewCertArmAtStart = true // CP1 start: R3(a) arms at the start view (draft 7)
	if start := ViewNumber(q + 1); start > state.View {
		log.Warn("hotstuff: CP1 snapshot start, pacemaker starts above the anchor",
			"view", start, "persistedView", state.View, "q", q)
		state.View = start
	}
	return nil
}

// serveViewReport is srv's handler, silent while a conflicting commit halts
// this node, also after a restart with the halt file. Two conflicting commits
// prove that the quorum rules were broken, or that this node's chain is wrong;
// its certificates are then no base for another member's vote floor. The same
// holds while a committed block that its own execution refused halts it.
func (s *Service) serveViewReport(srv *ViewReportServer) func(types.Hash, peer.ID) ([]byte, bool) {
	var logged sync.Once
	return func(nonce types.Hash, from peer.ID) ([]byte, bool) {
		if s.silenced() {
			logged.Do(func() {
				log.Warn("hotstuff: view report requests are not answered, node halted", "from", from)
			})
			return nil, false
		}
		body, ok := srv.Serve(nonce, from)
		if !ok || s.silenced() { // halted while the report was built
			return nil, false
		}
		return body, true
	}
}

// startViewReports serves V14-1 view reports on a profile-1 member, and,
// with AllowFloorFromReports and
// while the engine abstains (AM43), runs the requester rounds until a floor
// is journalled. A transport without the protocol keeps the v1.3 behaviour.
func (s *Service) startViewReports() {
	net, ok := s.p2p.(ViewReportNetwork)
	ce := s.consensusEngine()
	if !ok || ce == nil {
		return
	}
	if _, _, _, _, err := ce.ViewReportParams(); err != nil {
		return
	}
	net.ServeViewReports(s.serveViewReport(NewViewReportServer(ce, 0, s.rotor.IsRegisteredPeer)))
	if _, pending := ce.VoteFloor(); !pending {
		return
	}
	if !s.floorFromReports {
		log.Warn("hotstuff: abstaining until a commit above the vote floor is held; the floor comes from the operator only (--consensus.vote-floor)")
		return
	}
	ce.setFloorFromReports()
	log.Warn("hotstuff: abstaining until a commit above the vote floor is held; 2f+1 signed view reports give a floor or raise it (V14-1)",
		"minFloor", s.viewReportMinFloor)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		RunViewReportCollection(s.ctx, ce, net, ViewReportConfig{MinFloor: s.viewReportMinFloor, StoredView: func() (ViewNumber, error) {
			view, _, err := s.storedHeaderView()
			return view, err
		}, OnFloor: s.journalReportFloor, Listed: s.arrived.addAnswer})
	}()
}

// startViewCerts serves /rpc/view_cert/1 on a profile-1 engine (members
// only, one reply per member per second, a limiter of its own) and runs the
// R3 asker on a profile-1 member until the service stops. A transport
// without the protocol keeps the v1.3 behaviour.
func (s *Service) startViewCerts() {
	net, ok := s.p2p.(ViewCertNetwork)
	ce := s.consensusEngine()
	if !ok || ce == nil {
		return
	}
	ce.mu.Lock()
	ready := ce.viewCertReadyLocked()
	ce.mu.Unlock()
	if !ready {
		return
	}
	server := NewViewCertServer(ce, 0)
	server.SetMemberMap(s.rotor.IsRegisteredPeer)
	net.ServeViewCerts(server.Serve)
	client := NewViewCertClient(ce, net)
	client.SetMemberMap(s.rotor.IsRegisteredPeer)
	client.listed = s.arrived.addAnswer
	if !client.Start() {
		return
	}
	s.viewCertClient = client
	if s.viewCertArmAtStart {
		client.ArmStart()
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		<-s.ctx.Done()
		client.Stop()
	}()
}

// HeldBlockRepusher is the optional extension of BlockProducer that lets a
// restarted profile-1 leader re-send the block it is bound to in its start
// view (AM42 item 1, restart_repropose.go).
type HeldBlockRepusher interface {
	// HeldBlock returns the block hash when this node holds it (header and
	// body), nil otherwise.
	HeldBlock(hash types.Hash) block.IBlock
	// RepushBlock pushes a held block to the peers again, as a freshly
	// sealed block is pushed before its proposal.
	RepushBlock(b block.IBlock) error
}

// announceStartView runs the engine's start announcement for view. A
// profile-1 leader bound to a block in view gets that block as this node
// holds it; when the engine allows the re-proposal, the block is re-pushed
// and handed to the propose path as a freshly sealed one is (the miner's
// re-proposal of an already-imported block does the same). sent reports
// whether a Timeout was sent, acted whether the announcement did anything in
// view (a Timeout or the re-proposal): a Timeout may itself complete the TC
// and move the engine on, so a view change after the call does not mean the
// announcement did nothing. A re-proposal that was decided but then sent
// nothing (the view moved before the settle step) is not acted.
func (s *Service) announceStartView(ce *ConsensusEngine, view ViewNumber) (sent, acted bool, err error) {
	// A halted node announces nothing, at the start or when sync reports
	// caught up: the re-push of a held block does not pass haltDropsOutput.
	if s.silenced() {
		return false, false, nil
	}
	var (
		blk  block.IBlock
		held *StartViewBlock
	)
	if bound, ok := ce.StartViewBinding(view); ok {
		blk, held = s.heldStartViewBlock(bound)
	}
	sent, repropose, err := ce.AnnounceStartViewWith(view, held)
	if err != nil || !repropose {
		return sent, sent, err
	}
	return false, s.repushStartViewBlock(ce, view, blk, held), nil
}

// repushStartViewBlock re-pushes blk, the block a restarted leader is bound
// to in view (held as the chain holds it), and proposes it. The engine lock
// was released after the engine allowed the re-proposal, so the decision is
// taken again before the push and once more, together with the proposal
// itself, after it (ProposeStartViewBlock): a view that moved on gets
// nothing (the block is never proposed in a later view through this path),
// a lock that moved past the block gets Timeout(view), and a member that
// gave the view up meanwhile (its own Timeout) gets nothing either. It
// reports whether anything left for view: the proposal (the block handed to
// onBlockReady) or a Timeout(view) from either re-check.
func (s *Service) repushStartViewBlock(ce *ConsensusEngine, view ViewNumber, blk block.IBlock, held *StartViewBlock) bool {
	if ok, timedOut, err := ce.CheckStartViewReproposal(view, held); err != nil || !ok {
		log.Warn("hotstuff: start view's block not re-pushed", "view", view,
			"block", blk.Hash().Hex()[:12], "timedOut", timedOut, "err", err)
		return timedOut
	}
	if err := s.blockProducer.(HeldBlockRepusher).RepushBlock(blk); err != nil {
		log.Warn("hotstuff: re-push of the start view's block failed", "view", view,
			"block", blk.Hash().Hex()[:12], "err", err)
	}
	acted, err := ce.ProposeStartViewBlock(view, held, blk.TxHash())
	if err != nil {
		log.Warn("hotstuff: re-proposal of the start view's block failed", "view", view,
			"block", blk.Hash().Hex()[:12], "err", err)
	}
	return acted
}

// heldStartViewBlock reads hash from the chain through the block producer,
// nil when the producer cannot, the block is not held, or its header is not
// a profile-1 header.
func (s *Service) heldStartViewBlock(hash types.Hash) (block.IBlock, *StartViewBlock) {
	rp, ok := s.blockProducer.(HeldBlockRepusher)
	if !ok {
		return nil, nil
	}
	blk := rp.HeldBlock(hash)
	if blk == nil || blk.Hash() != hash {
		return nil, nil
	}
	hdr, ok := blk.Header().(*block.Header)
	if !ok {
		return nil, nil
	}
	view, _, _, err := decodeProfile1Extra(hdr.Extra)
	if err != nil {
		log.Warn("hotstuff: start view's block header does not decode", "block", hash.Hex()[:12], "err", err)
		return nil, nil
	}
	return blk, &StartViewBlock{Hash: hash, ParentHash: hdr.ParentHash, HeaderView: view}
}

// TopicPeerCounter is implemented by a transport that can count the peers
// subscribed to a gossip topic.
type TopicPeerCounter interface {
	TopicPeerCount(topic string) int
}

// startAnnounceStartView runs AM42 item 1 for a profile-1 member that
// started with a stored view (a journal start, not CP1, which opens R3(a)
// without an announce): once a peer is subscribed to the consensus topic,
// so the Timeout is not published into an empty topic (its byte-identical
// re-sends would then be held back by the duplicate caches), the engine
// announces the view. If it sends no Timeout, R3(a) opens here instead. A
// transport that cannot count topic peers gets no early Timeout (signing
// one before any peer is up would forbid the vote in the view for
// nothing): the view timer announces the view, and R3(a) opens at once.
// Nothing is done once the node has left its start view.
func (s *Service) startAnnounceStartView() {
	ce := s.consensusEngine()
	if ce == nil || !s.journalStart || s.viewCertArmAtStart || s.p2p == nil {
		return
	}
	ce.mu.Lock()
	ok := ce.profile1() && ce.isMember()
	ce.mu.Unlock()
	if !ok {
		return
	}
	view := ce.CurrentView()
	client := s.viewCertClient
	counter, ok := s.p2p.(TopicPeerCounter)
	if !ok {
		log.Warn("hotstuff: transport cannot count consensus-topic peers; no start announcement (AM42)", "view", view)
		if client != nil {
			client.ArmStart()
		}
		return
	}
	topic := s.gossipTopic + s.p2p.Encoding().ProtocolSuffix()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for counter.TopicPeerCount(topic) == 0 {
			if ce.CurrentView() != view {
				return
			}
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(announceStartPoll):
			}
		}
		sent, _, err := s.announceStartView(ce, view)
		if err != nil {
			log.Warn("hotstuff: start view announcement failed", "view", view, "err", err)
			return
		}
		if !sent && client != nil {
			client.ArmStart()
		}
	}()
}

// announceStartPoll is how often the start announcement checks for a
// consensus-topic peer.
const announceStartPoll = 100 * time.Millisecond

// NotifyCaughtUp implements the sync layer's CaughtUpNotifier (AM42): this
// node left catch-up, so consensus re-arms its view timer at the base
// timeout, votes on a standing proposal if it may, or announces its view.
//
// The leader of a start view it was bound to a block in at the start (a
// restored proposal or seal reservation, profile 1) is handled as by the
// start announcement, which re-proposes that block or times the view out:
// OnCaughtUp alone would sit out the timer after a restored proposal, or
// time out a view whose block could still be re-proposed. Whichever of the
// two runs first acts; the other does nothing in that view.
func (s *Service) NotifyCaughtUp() {
	ce := s.engine.Engine()
	if ce == nil {
		return
	}
	if view := ce.CurrentView(); ce.LeadsView(view) {
		if _, bound := ce.StartViewBinding(view); bound {
			_, acted, err := s.announceStartView(ce, view)
			if err != nil {
				log.Warn("hotstuff: caught-up handling failed", "err", err)
			}
			// The report is applied once. The announcement's own Timeout
			// can complete the TC and move the engine on: the report was
			// then used in view, and OnCaughtUp in the next view would
			// time that one out at once as well.
			if acted || ce.CurrentView() == view {
				return
			}
			// A QC or TC moved the engine on while the block was read or
			// re-pushed (a re-proposal decided but never sent counts as
			// nothing); the announcement did nothing, and the report now
			// belongs to the new view.
		}
	}
	if err := ce.OnCaughtUp(); err != nil {
		log.Warn("hotstuff: caught-up handling failed", "err", err)
	}
}

// logV14StartRule applies the V14-1 start rule on a profile-1 member and
// logs it in one line ("hotstuff: V14-1 start rule E/S"). E is the
// maximal enter() over the certificates the engine holds after the restore,
// S the highest view the key may have signed: the vote record and the vote floor in force (call it
// after applyVoteFloor). E >= S: consistent, nothing changes. E < S
// with a journal (first upgrade from v1.3, a v1.3 interlude, a damaged
// entry section): no abstention, the node signs by its vote record as the
// pin does, but withholds V14-1 view reports until it holds a certificate
// with enter() >= S. No journal: S is the operator floor, and without one
// the member abstains (AM43) and sends no report.
func logV14StartRule(ce *ConsensusEngine, state *ConsensusState, noJournal bool) {
	if !ce.profile1() {
		return
	}
	enter, signed := ce.startRule(state)
	if noJournal {
		log.Warn("hotstuff: V14-1 start rule E/S", "E", enter, "S", signed, "mode", "no-journal")
		return
	}
	if enter >= signed {
		log.Info("hotstuff: V14-1 start rule E/S", "E", enter, "S", signed, "mode", "consistent")
		return
	}
	ce.WithholdViewReportsBelow(signed)
	log.Warn("hotstuff: V14-1 start rule E/S", "E", enter, "S", signed, "mode", "withhold-reports")
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common"
	block "github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/internal/synclegacy"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

// hotStuffExtraMagic is the 4-byte prefix HotStuff writes into every consensus
// block's header extra-data (mirrors hotstuff.extraMagic "N42H"). A local head
// carrying it is a consensus block whose same-height sibling can be switched to;
// blocks below the consensus start height are plain replay blocks without it.
var hotStuffExtraMagic = []byte("N42H")

// headIsConsensusBlock reports whether the local head is a HotStuff consensus
// block (extra-data begins with the N42H magic). Checked inline to avoid a
// sync -> consensus/hotstuff import.
func headIsConsensusBlock(chain common.IBlockChain) bool {
	head := chain.CurrentBlock()
	if head == nil {
		return false
	}
	h, ok := head.Header().(*block.Header)
	if !ok || len(h.Extra) < len(hotStuffExtraMagic) {
		return false
	}
	return string(h.Extra[:len(hotStuffExtraMagic)]) == string(hotStuffExtraMagic)
}

// headIsSnapshotPivot reports whether self, the committed head, is the block
// whose state was installed from a snapshot. Members of other clients that
// started from the same snapshot hold only its header and cannot serve it.
func (s *Service) headIsSnapshotPivot(self uint64) bool {
	db := s.cfg.chain.DB()
	if self == 0 || db == nil {
		return false
	}
	var bounds rawdb.SnapshotBounds
	err := db.View(s.ctx, func(tx kv.Tx) (err error) {
		bounds, _, err = rawdb.ReadSnapshotBounds(tx)
		return err
	})
	if err != nil {
		log.Warn("hotstuff catch-up: snapshot marker not read, starting at the own head", "head", self, "err", err)
		return false
	}
	return bounds.IsSnapshot() && bounds.StateFrom == self
}

// genesisForkRecovery reports whether a catch-up round whose committed head
// is genesis may import with branch-switch authority. The equal-height fork
// recovery above keys off a consensus head block, which genesis is not, so a
// node whose applied head is an abandoned height-1 sibling (a VIEW-1 block
// sealed and applied before the view's TC; under the profile-1 timer floor
// the leader seals at parent.time+8 s, so this is common at chain start)
// requested 1..target without authority forever: the committed height-1
// block was future-queued as a passive sibling switch on every round and
// the node stayed at height 0. The authority is granted only once a
// verified CommitQC has named a committed block above genesis (CatchUpTo,
// CatchUpToHash, a Decide anchor): the commit is what authorizes leaving the
// abandoned sibling. It is sticky, like the above-genesis path: from then on
// every round at a genesis head is authorized, including rounds whose target
// came from a peer's height claim, until the committed head moves. That
// claim never grants it by itself. Which branch a round may import is
// bounded as on the above-genesis path: under syncanchor Enforce only the
// QC-anchored prefix executes, and the unwind keeps its lineage checks and
// the committed-block floor. With applied == genesis the authority is a no-op.
func (s *Service) genesisForkRecovery(self uint64) bool {
	return self == 0 && s.verifiedCommitTarget.Load() > 0
}

// catchUpInterval is how often a leader-driven node polls whether it has fallen
// behind peers in HEIGHT. A node that committed a view but couldn't import the
// block (or produced a startup fork) lags in height while its VIEW stays in
// sync, so the view-gap OutputSyncRequired never fires — height polling catches
// exactly that case.
const catchUpInterval = 8 * time.Second

// maxCommittedTargets bounds CommitQC hashes waiting for their block bodies.
// Healthy operation keeps only a handful; the cap prevents an adversarial or
// badly delayed stream from growing the map without limit.
const maxCommittedTargets = 512

// maxObservedBlockNumbers retains recent hash->number bindings seen on any
// block ingress path. The binding is safe to use only after the exact hash has
// a verified CommitQC, which CatchUpToHash enforces.
const maxObservedBlockNumbers = 2048

// CatchUp pulls the canonical chain from the most-advanced peer by range and
// inserts it, letting ForkChoice reorg us off a startup fork onto the converged
// chain. It is invoked by the HotStuff engine via OutputSyncRequired (a Decide
// whose view is far ahead of ours means we are behind). Implements
// hotstuff.BlockFetcher.CatchUp.
func (s *Service) CatchUp() {
	self := currentBlockNumber(s.cfg.chain)
	if !synclegacy.PeerSelect.On() {
		// Same highest-claim target, but a peer whose claim already failed to
		// produce blocks (back-off) or that is classified bad no longer steers
		// it (catchup_peers.go).
		if highest, ok := s.catchUpHighestClaim(self); ok {
			s.enqueueCatchUp(highest)
		}
		return
	}
	highest, peers := s.cfg.p2p.Peers().BestPeers(5, self)
	if highest == nil || len(peers) == 0 || highest.Cmp(self) <= 0 {
		return // nobody is ahead of us
	}
	s.enqueueCatchUp(highest.Uint64())
}

// CatchUpTo pulls through an authenticated consensus target without depending
// on remote heights cached during the P2P status handshake. HotStuff can
// advance several dozen blocks before the periodic status refresh, so a
// restarted validator otherwise catches only to that stale advertised height
// and then falls farther behind while new CommitQCs continue arriving.
//
// The caller obtains target from a verified CommitQC. Range responses still
// undergo the normal block validation/import path; the target only selects how
// far to ask connected peers for data.
func (s *Service) CatchUpTo(target uint64) {
	s.noteVerifiedCommitTarget(target)
	s.observeSyncMode(false) // S5 time sample (no-op with the pipeline off)
	self := currentBlockNumber(s.cfg.chain)
	if self == nil || target <= self.Uint64() {
		return
	}
	s.enqueueCatchUp(target)
}

// CatchUpToHash records a CommitQC-authenticated hash whose block number is not
// locally available yet. Whichever block ingress path sees the body first will
// promote it to a numeric, coalesced range target. On profile 1 a block at or below the
// committed head is not imported: it was executed before the head moved past it, or it
// is beside the committed chain. Its header is handed on (FetchForCommittedHead).
func (s *Service) CatchUpToHash(hash types.Hash) {
	s.catchUpToHash(hash, func(h types.Hash) {
		if s.profile1Chain() {
			s.FetchForCommittedHead(h)
		} else {
			s.FetchBlockByHash(h)
		}
	})
}

// CatchUpToParent is CatchUpToHash for the block a leader builds on. No commit names it
// for certain, so it is always fetched for an import.
func (s *Service) CatchUpToParent(hash types.Hash) { s.catchUpToHash(hash, s.FetchBlockByHash) }

func (s *Service) catchUpToHash(hash types.Hash, fetch func(types.Hash)) {
	if hash == (types.Hash{}) {
		return
	}
	// The consensus layer passes only CommitQC-verified hashes: an S1 anchor.
	if syncanchor.Current() != syncanchor.Off {
		s.anchors.noteAnchor(hash)
	}
	s.committedTargetLock.Lock()
	if s.committedTargets == nil {
		s.committedTargets = make(map[types.Hash]struct{})
	}
	if len(s.committedTargets) >= maxCommittedTargets {
		for oldest := range s.committedTargets {
			delete(s.committedTargets, oldest)
			break
		}
	}
	s.committedTargets[hash] = struct{}{}
	observedNumber, alreadyObserved := s.observedBlockNumber[hash]
	if alreadyObserved {
		delete(s.committedTargets, hash)
	}
	_, refused := s.refusedForView[hash]
	delete(s.refusedForView, hash)
	s.committedTargetLock.Unlock()
	if alreadyObserved {
		if refused {
			// Its body was thrown away, and peers serve a range only up to
			// their committed head, which may not have reached it yet.
			fetch(hash)
		}
		s.noteVerifiedCommitTarget(observedNumber)
		go s.enqueueCatchUp(observedNumber)
		return
	}

	if blk, _ := s.cfg.chain.GetBlockByHash(hash); blk != nil {
		s.observeCatchUpBlock(hash, blk.Number64().Uint64())
		return
	}
	fetch(hash)
}

// noteRefusedForView remembers that the block hash was refused for its header
// view.
func (s *Service) noteRefusedForView(hash types.Hash) {
	s.committedTargetLock.Lock()
	defer s.committedTargetLock.Unlock()
	if s.refusedForView == nil {
		s.refusedForView = make(map[types.Hash]struct{})
	}
	if len(s.refusedForView) >= maxCommittedTargets {
		for oldest := range s.refusedForView {
			delete(s.refusedForView, oldest)
			break
		}
	}
	s.refusedForView[hash] = struct{}{}
}

// CatchUpToCommitted is CatchUpToHash for a CommitQC-verified hash whose
// block number the caller authenticated as well (the number comes from the
// QC block's own header, whose hash equals the verified QC.BlockHash). The
// binding makes the request a numeric range target at once instead of a
// by-hash fetch. The caller must have verified the QC; nothing here does.
func (s *Service) CatchUpToCommitted(hash types.Hash, number uint64) {
	if hash == (types.Hash{}) || number == 0 {
		return
	}
	s.observeCatchUpBlock(hash, number)
	s.CatchUpToHash(hash)
}

// observeCatchUpBlock remembers a hash->number binding even when the block is
// only future-queued and not yet in the database. CommitQC usually follows the
// direct-pushed proposal body, so retaining this observation lets the later
// CatchUpToHash immediately request a full range instead of waiting for the
// same body to become executable one ancestor at a time.
func (s *Service) observeCatchUpBlock(hash types.Hash, number uint64) {
	s.committedTargetLock.Lock()
	if s.observedBlockNumber == nil {
		s.observedBlockNumber = make(map[types.Hash]uint64)
	}
	if _, exists := s.observedBlockNumber[hash]; !exists && len(s.observedBlockNumber) >= maxObservedBlockNumbers {
		for oldest := range s.observedBlockNumber {
			delete(s.observedBlockNumber, oldest)
			break
		}
	}
	s.observedBlockNumber[hash] = number
	_, pending := s.committedTargets[hash]
	if pending {
		delete(s.committedTargets, hash)
	}
	s.committedTargetLock.Unlock()
	if pending {
		// The hash is CommitQC-authenticated and the body binds it to number.
		s.noteVerifiedCommitTarget(number)
		go s.enqueueCatchUp(number)
	}
}

// catchUpGraceEnvVar is the grace period, in milliseconds, to withhold a
// lag-exactly-1 catch-up request so the normal proposal/commit path has a
// chance to deliver the block first. 0 (default, unset, or invalid) preserves
// today's behaviour: request immediately, same as a lag >= 2 request.
const catchUpGraceEnvVar = "N42_HOTSTUFF_CATCHUP_GRACE_MS"

func catchUpGraceDuration() time.Duration {
	v := os.Getenv(catchUpGraceEnvVar)
	if v == "" {
		return 0
	}
	ms, err := strconv.Atoi(v)
	if err != nil || ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// enqueueCatchUp coalesces concurrent requests to their highest target and
// drains targets that arrive during an import. A simple in-progress guard is
// insufficient: it drops every newer CommitQC while the first range is being
// inserted, so a fast chain outruns the restarted node forever.
//
// When N42_HOTSTUFF_CATCHUP_GRACE_MS > 0 and target == self+1 (the trivial
// steady-state case under depth-1 deferred execution, where the matching
// proposal is normally already arriving on the normal path), the request is
// withheld for the grace period instead of being issued immediately. If the
// head has not advanced to >= target by the end of the grace, the deferred
// target is handed to enqueueCatchUpNow exactly like an immediate request —
// including the equal-height fork-recovery start, which only depends on the
// head state observed when catchUpTo actually runs. A lag >= 2 always goes
// through immediately, same as today.
func (s *Service) enqueueCatchUp(target uint64) {
	if grace := catchUpGraceDuration(); grace > 0 {
		if self := currentBlockNumber(s.cfg.chain); self != nil && target == self.Uint64()+1 {
			s.deferCatchUp(target, grace)
			return
		}
	}
	s.enqueueCatchUpNow(target)
}

// deferCatchUp remembers target as the pending lag-1 catch-up and, if no
// grace timer is already running, starts one. Only one timer runs at a time;
// a later deferral while a timer is in flight just updates the remembered
// target, which the running timer re-reads at expiry — self-healing if the
// normal path or a separate lag >= 2 request already advanced the head.
func (s *Service) deferCatchUp(target uint64, grace time.Duration) {
	s.catchUpGraceTarget.Store(target)
	log.Debug("hotstuff catch-up: lag-1 request deferred", "target", target, "grace", grace)
	if !s.catchUpGraceTimer.CompareAndSwap(false, true) {
		return // a timer is already running and will see the updated target
	}
	go func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-s.ctx.Done():
			s.catchUpGraceTimer.Store(false)
			return
		}
		pending := s.catchUpGraceTarget.Swap(0)
		s.catchUpGraceTimer.Store(false)
		if pending == 0 {
			return
		}
		if self := currentBlockNumber(s.cfg.chain); self != nil && self.Uint64() >= pending {
			return // the normal proposal/commit path delivered it during the grace
		}
		log.Info("hotstuff catch-up: grace expired, requesting", "target", pending)
		s.enqueueCatchUpNow(pending)
	}()
}

// enqueueCatchUpNow is the original, unconditional coalesce-and-drain path
// (today's enqueueCatchUp), used directly for lag >= 2 and for a lag-1
// request once its grace period has expired without the head catching up.
func (s *Service) enqueueCatchUpNow(target uint64) {
	for {
		previous := s.catchUpTarget.Load()
		if target <= previous || s.catchUpTarget.CompareAndSwap(previous, target) {
			break
		}
	}
	if !s.catchUpInProgress.CompareAndSwap(false, true) {
		return
	}

	ran, entered := false, false
	startHead := currentBlockNumberOrZero(s.cfg.chain)
	for {
		nextTarget := s.catchUpTarget.Swap(0)
		s.commitsRefused = false
		if nextTarget > 0 && s.catchUpEntered(nextTarget) {
			entered = true
		}
		if nextTarget > 0 && s.catchUpRunner != nil {
			ran = s.catchUpRunner(nextTarget) || ran // test seam
		} else if nextTarget > 0 {
			peers := s.catchUpPeerSet()
			if len(peers) > 0 {
				ran = true
				// S2: a gap beyond the live window (or Range mode) runs the
				// parallel pipeline; it hands forks, unknown ancestors and
				// evicted tails back to the serial path.
				if !s.usePipeline(nextTarget) {
					s.catchUpTo(nextTarget, peers)
				} else if fallback, reached := s.pipelineCatchUp(nextTarget); fallback != "" {
					s.catchUpTo(reached, s.catchUpPeerSet())
				}
			}
		}

		// Release ownership, then close the race with a target enqueued just
		// before the store. Either this goroutine reacquires and drains it, or
		// the enqueuer acquired ownership and will do so.
		s.catchUpInProgress.Store(false)
		if s.catchUpTarget.Load() == 0 || !s.catchUpInProgress.CompareAndSwap(false, true) {
			if ran && entered && currentBlockNumberOrZero(s.cfg.chain) > startHead {
				s.notifyCaughtUp("catch-up exit") // AM42, once per worker exit
			}
			return
		}
	}
}

// catchUpEntered reports whether a catch-up pass towards target is a real
// catch-up mode entry (AM42), by the entry rule itself: the node is in S5
// Range mode, or target lies more than the Range entry gap (enterGap, the
// live window L) above the head -- the far-behind rule that also routes the
// pass to the parallel pipeline (usePipeline). The worker exit notifies
// consensus only after such a pass, and only when the head moved. A pass
// that pulled the block a just-arrived CommitQC certified (head+1,
// "committed block not executed locally") or a block at the head ran while
// this node was live; its exit is not a transition out of catch-up and must
// not announce the view with a Timeout (stk1 B1: node0 lost views 125, 133
// and 141 that way).
func (s *Service) catchUpEntered(target uint64) bool {
	if PipelineOn() && s.syncModes.current() == syncModeRange {
		return true
	}
	return s.farBehind(target, currentBlockNumberOrZero(s.cfg.chain))
}

// farBehind is the catch-up entry gap: target more than enterGap above head.
func (s *Service) farBehind(target, head uint64) bool {
	return target > head && target-head > s.syncModes.enterGap()
}

// catchUpTo runs catch-up rounds towards target while they make progress.
// A round fetches at most catchUpWindowBlocks per request (plus anchor
// look-ahead windows), so a long gap takes several rounds; each one is the
// round the next tick would run, started at once instead of 8 s later.
func (s *Service) catchUpTo(target uint64, peers []peer.ID) {
	defer s.dropCatchUpPrefetch()
	var from uint64
	for {
		before := currentBlockNumberOrZero(s.cfg.chain)
		s.catchUpWindowCut = 0
		s.catchUpRound(target, peers, from)
		after := currentBlockNumberOrZero(s.cfg.chain)
		// Only a round whose last response was a full window, imported,
		// ending below target continues; a round that ended for any other
		// reason (peers stored no more, failures, a held tail) ends as before.
		// The continuation starts right above that window: it extends the
		// block just imported from the same peer, so it needs neither the
		// fork-recovery start one block lower nor branch-switch authority,
		// and it matches the window prefetched meanwhile.
		from = s.catchUpWindowCut
		if from == 0 || after <= before && from <= after+1 || from > target || s.ctx.Err() != nil {
			return
		}
		if peers = s.catchUpPeerSet(); len(peers) == 0 {
			return
		}
	}
}

// catchUpRound is one catch-up round towards target. from > 0 continues a
// round cut at the window cap: the round starts at from, without authority.
func (s *Service) catchUpRound(target uint64, peers []peer.ID, from uint64) {
	// S1 enforce: a held tail that a later anchor (Decide, commit target)
	// authenticated is executed first, before anything new is fetched.
	if syncanchor.Current() == syncanchor.Enforce {
		head := currentBlockNumber(s.cfg.chain)
		s.releaseAnchoredTail(head != nil && (head.Uint64() > 0 && headIsConsensusBlock(s.cfg.chain) || s.genesisForkRecovery(head.Uint64())))
	}
	self := currentBlockNumber(s.cfg.chain)
	if self == nil || target <= self.Uint64() {
		return
	}

	// Default (pure height lag): pull only the blocks above our head.
	start := self.Uint64() + 1
	authorized := false
	// Equal-height fork recovery: when our head is a HotStuff consensus block
	// (carries the N42H magic), a losing applied sibling can be reverted onto the
	// converged branch. Start ONE block lower so the fetched range includes the
	// WINNING sibling at our head height, and insert WITH branch-switch authority
	// so ForkChoice unwinds our losing sibling. Without this, a node that
	// committed a view on a losing same-height sibling fetches head+1 forever —
	// its parent (the winning sibling) is never requested, so the range never
	// connects and the head is pinned (observed: a node stuck on a 13013144
	// sibling re-requesting 13013145.. indefinitely). Replay blocks below the
	// consensus start height lack the magic and keep the head+1 path, since
	// re-inserting one trips VerifyHeader -> BAD BLOCK. Re-inserting our own
	// canonical head (the no-fork case) is a harmless already-known skip.
	if from > 0 {
		start = from
	} else if self.Uint64() > 0 && headIsConsensusBlock(s.cfg.chain) {
		authorized = true
		// The head a snapshot was installed at is committed and has no
		// sibling to switch to, and most members that started from the same
		// snapshot may hold no body for it: as at genesis, only the authority
		// is needed, for a losing block applied above it.
		if !s.headIsSnapshotPivot(self.Uint64()) {
			start = self.Uint64()
		}
	} else if s.genesisForkRecovery(self.Uint64()) {
		// The committed head is genesis (no N42H magic, never re-inserted):
		// the range already starts at height 1, where the winning sibling
		// sits, and only the authority is missing.
		authorized = true
	}
	// Deep-fork backtrack: a node that applied MORE than one losing block
	// (view-change churn) rejects the fetched range with unknown-ancestor —
	// the winning sibling at start-1 is not in the range, so its parent is
	// never importable. Walk the start down one block per unknown-ancestor
	// failure (bounded well inside the 256-block undo window) until the range
	// reaches back to the common ancestor. Only meaningful on the authorized
	// path; a plain height lag never unwinds.
	//
	// Range shrink: when every peer rejects the request outright (no block
	// returned), the tail of the range is usually past what peers have
	// stored — the target comes from a CommitQC, while a peer writes the
	// canonical row only after its deferred import. Peers that predate the
	// server-side prefix serving fail the whole range on the first missing
	// block, so halve the count and retry the same start instead of
	// re-sending the identical failing range on every tick. Bounded by
	// log2(maxRequestBlocks) extra rounds, and not counted as a backtrack.
	const maxForkBacktrack = 32
	countCap := catchUpWindowBlocks()
	lookahead := 0
	lookaheadHead := currentBlockNumberOrZero(s.cfg.chain)
	var lastLookahead uint64
	askedCommitQC, askedAbove := false, false
	var anchoredTo uint64
	s.catchUpHeadPeers, s.catchUpFailedAt = nil, nil
	all, ordered := peers, s.orderCatchUpPeers(peers, start)
	peers = ordered
	for attempt := 0; attempt <= maxForkBacktrack; {
		if start > target || s.commitsRefused {
			return
		}
		count := target - start + 1
		if count > countCap {
			count = countCap
		}
		end := start + count - 1
		req := &sync_pb.BodiesByRangeRequest{
			StartBlockNumber: utils.ConvertUint256IntToH256(uint256.NewInt(start)),
			Count:            count,
			Step:             1,
		}
		log.Info("hotstuff catch-up: requesting range",
			"from", start, "to", end, "target", target, "self", self.Uint64(), "peers", len(peers), "attempt", attempt)
		done, allRejected := s.catchUpRangeTo(req, peers, authorized, start, end, target)
		// Above the own head: every peer answered, and none has a block at start.
		// A smaller range brings nothing either.
		nothingAbove := allRejected && askedAbove && !s.catchUpRefused
		if nothingAbove && s.anchors.tailLen() == 0 {
			return
		}
		if allRejected && !nothingAbove && count > 1 {
			countCap = count / 2
			log.Info("hotstuff catch-up: every peer rejected the range, shrinking",
				"from", start, "count", count, "next", countCap)
			continue
		}
		if done {
			// The range starts at the own head, so a peer that sends one block an
			// answer sends the block we have. It is on our branch: go on above it.
			if s.catchUpOwnHead && !askedAbove {
				askedAbove = true
				if next := s.appliedAuthedTop(currentBlockNumberOrZero(s.cfg.chain)) + 1; next > start && next <= target {
					start = next
					countCap = catchUpWindowBlocks()
					continue
				}
			}
			// S1 enforce: a stretch without an embedded QC (n42-26 leaders do
			// not embed one) leaves the range unanchored. Fetch above it for
			// the next QC, or re-fetch bodies the tail bound evicted once
			// their hashes were anchored, instead of stalling until the next
			// tick.
			// The same start twice in a row made no progress: stop fetching
			// and ask commit_qc/1 instead of re-requesting the same blocks.
			// The look-ahead budget bounds rounds that make no progress; one
			// that keeps moving the head keeps going (windowed requests need
			// one look-ahead per window).
			if head := currentBlockNumberOrZero(s.cfg.chain); head > lookaheadHead {
				lookahead, lookaheadHead = 0, head
				peers = s.catchUpPeersNow(ordered, all)
			}
			if next, ok := s.anchorNextStart(target, authorized); ok && lookahead < maxAnchorLookahead && next != lastLookahead {
				lookahead++
				lastLookahead = next
				log.Info("hotstuff catch-up: fetching further for an anchor",
					"from", next, "target", target, "lookahead", lookahead)
				start = next
				countCap = catchUpWindowBlocks()
				continue
			}
			// v1.1: a tail no fetched header anchors is anchored by
			// commit_qc/1 (sync standard §5.2), once per stretch that it anchored.
			if !askedCommitQC && syncanchor.Current() == syncanchor.Enforce && s.anchors.tailLen() > 0 {
				askedCommitQC = true
				if s.anchorTailViaCommitQC(peers, authorized) > 0 {
					// Continue from the executed frontier: the released
					// blocks are executed but the canonical head may not
					// have reached them yet.
					cur := currentBlockNumberOrZero(s.cfg.chain)
					if reached := s.appliedAuthedTop(cur); reached < target {
						if reached > anchoredTo {
							anchoredTo, lookahead = reached, 0
							askedCommitQC, askedAbove = false, false
							peers = s.catchUpPeersNow(ordered, all)
						}
						start = reached + 1
						if authorized && reached == cur && !s.headIsSnapshotPivot(cur) {
							start = cur
						}
						countCap = catchUpWindowBlocks()
						continue
					}
				}
			}
			return
		}
		if !authorized || start <= 1 {
			return
		}
		start-- // unknown-ancestor on every peer: reach one block deeper
		attempt++
	}
}

// catchUpRange fetches [start, highest] from the given peers and inserts it.
// done is true when the round is DONE (imported, or failed for a reason that
// deeper backtracking cannot fix); false when every peer failed with
// unknown-ancestor and the caller should retry one block lower. allRejected
// reports that no peer returned a single block (every request errored or came
// back empty), which a smaller range may fix.
func (s *Service) catchUpRange(req *sync_pb.BodiesByRangeRequest, peers []peer.ID, authorized bool, start, highest uint64) (done, allRejected bool) {
	return s.catchUpRangeTo(req, peers, authorized, start, highest, highest)
}

// catchUpRangeTo is catchUpRange with the round's target: while a response
// is imported, the next window above it (up to target) is prefetched from
// the same peer (catchup_prefetch.go).
func (s *Service) catchUpRangeTo(req *sync_pb.BodiesByRangeRequest, peers []peer.ID, authorized bool, start, highest, target uint64) (done, allRejected bool) {
	sawUnknownAncestor := false
	progressed := false
	heldOnly := false // S1 enforce: a range arrived but nothing in it was anchored yet
	var reached uint64
	rejected := 0
	s.catchUpOwnHead, s.catchUpRefused = false, false
	h := hostOf(s.cfg.p2p)
	for i, pid := range peers {
		if progressed && !s.catchUpCanExtend([]peer.ID{pid}, reached, highest) {
			continue // this peer claims nothing above what is already imported
		}
		if peerRefusesRange(h, s.cfg.p2p, pid) {
			// Its multistream refused /1 and it does not speak /2 (a client
			// with range serving off): asking again only repeats the refusal.
			rejected++
			continue
		}
		timeout, withinClaim := s.catchUpPeerRequest(pid, req, highest)
		if _, ok := s.catchUpHeadPeers[pid]; ok {
			withinClaim = false // it has shown where it stands, whatever it claims
		}
		ctx, cancel := context.WithTimeout(s.ctx, timeout)
		tReq := time.Now()
		fetched, err := s.catchUpFetch(ctx, pid, req)
		cancel()
		if err != nil {
			rejected++
			if _, atHead := s.catchUpHeadPeers[pid]; !atHead {
				s.catchUpRefused = true
			}
			// The smaller ranges of one refusal are not further failures.
			if errors.Is(err, ErrInvalidFetchedData) || s.catchUpFirstFailure(pid, start) {
				s.noteCatchUpRequestFailed(pid, err, withinClaim)
			}
			log.Warn("hotstuff catch-up: range request failed",
				"peer", pid.String()[:12], "from", start, "to", highest, "err", err)
			continue
		}
		if len(fetched) == 0 {
			rejected++
			if s.catchUpFirstFailure(pid, start) {
				s.noteCatchUpEmpty(pid, withinClaim)
			}
			log.Warn("hotstuff catch-up: range returned 0 blocks", "peer", pid.String()[:12])
			continue
		}
		s.noteCatchUpServed(pid, len(fetched), time.Since(tReq))
		if len(fetched) == 1 && start < highest && s.isOwnHead(fetched[0]) {
			s.catchUpOwnHead = true
			if s.catchUpHeadPeers == nil {
				s.catchUpHeadPeers = make(map[peer.ID]struct{})
			}
			s.catchUpHeadPeers[pid] = struct{}{}
			continue // nothing new: another peer may send more
		}
		delete(s.catchUpHeadPeers, pid)
		// Drop nil entries defensively — a partially decoded chunk stream can
		// leave holes, and a nil block panics every downstream .Hash()/.Number64()
		// (observed live: the catch-up tick panic-recover looping every 8s).
		blocks := make([]block.IBlock, 0, len(fetched))
		for _, b := range fetched {
			if b != nil {
				blocks = append(blocks, b)
			}
		}
		if len(blocks) == 0 {
			log.Warn("hotstuff catch-up: range contained only nil blocks", "peer", pid.String()[:12])
			continue
		}
		// S1 anchor gate: observe counts what enforce would refuse; enforce
		// executes only the prefix hash-linked to a verified CommitQC.
		heldTail := false
		anchored := false
		if mode := syncanchor.Current(); mode != syncanchor.Off {
			gate := s.anchorScreen(pid, blocks, mode)
			if gate.active && mode == syncanchor.Enforce {
				if gate.fault != "" {
					s.noteCatchUpInvalid(pid)
					log.Warn("hotstuff catch-up: range dropped, provable fault", "peer", pid.String()[:12],
						"fault", gate.fault, "from", start, "to", highest)
					continue
				}
				blocks = gate.exec
				anchored = true
				heldTail = s.anchors.tailLen() > 0
				if len(blocks) == 0 {
					// Not a fault (an honest stretch led by producers that do
					// not embed QCs looks the same), so no score: try the next
					// peer, whose range supersedes this held tail.
					heldOnly = true
					log.Info("hotstuff catch-up: nothing anchored yet, range held unexecuted",
						"peer", pid.String()[:12], "held", s.anchors.tailLen(), "unanchored", gate.unanchored)
					continue
				}
			}
		}
		// A full window below target: fetch the next one while this one
		// executes. The round's last response decides whether it stopped
		// at the window cap (catchUpTo).
		s.catchUpWindowCut = 0
		var cutNext uint64
		// Only a request of a whole window counts: one the shrink-on-reject
		// path cut down was sized to what the peer stores, not to the window.
		if last := fetched[len(fetched)-1]; last != nil && uint64(len(fetched)) == req.Count &&
			req.Count >= catchUpWindowBlocks() && last.Number64().Uint64() < target &&
			last.Hash() == blocks[len(blocks)-1].Hash() {
			cutNext = last.Number64().Uint64() + 1
			s.startCatchUpPrefetch(pid, cutNext, target)
		}
		blocks, imported, ierr := s.insertCatchUpBlocksMode(s.ctx, blocks, authorized, anchored)
		if s.commitsRefused {
			return true, false
		}
		if ierr == nil && imported == len(blocks) {
			s.catchUpWindowCut = cutNext
		}
		if len(blocks) == 0 {
			s.noteCatchUpInvalid(pid)
			log.Debug("hotstuff catch-up: dropped known bad range", "peer", pid.String()[:12])
			continue
		}
		// A taller fetched chain reorgs us off the fork. In the equal-height-fork
		// case we insert with branch-switch authority so the losing applied
		// sibling is reverted; otherwise plain InsertChain (which refuses to
		// revert an applied branch) suffices for a pure height lag.
		if ierr != nil {
			if errors.Is(ierr, consensus.ErrUnknownAncestor) ||
				strings.Contains(ierr.Error(), "sibling parent not applied") ||
				strings.Contains(ierr.Error(), "unknown ancestor") {
				sawUnknownAncestor = true
			}
			if errors.Is(ierr, consensus.ErrExecutionInvalid) {
				s.noteCatchUpInvalid(pid)
			} else if sentWrongCopy(ierr, fetched) {
				s.noteCatchUpWrongCopy(pid) // the next peer is asked now
			}
			log.Warn("hotstuff catch-up: insert failed", "err", ierr, "authorized", authorized,
				"from", blocks[0].Number64().Uint64(), "count", len(blocks), "imported", imported)
			// A PARTIAL import still advanced the applied head. Canonicalize the
			// imported prefix (via its tail block's embedded CommitQC) so the
			// next round starts ABOVE it — otherwise the canonical head stays
			// put and every 8s tick unwinds and re-executes the same prefix
			// (observed live: +1 block per round with a full replay each time).
			// If the guessed tail didn't actually land, CommitToCanonical skips
			// it harmlessly (block not in DB).
			if n := s.cfg.blockImportNotifier; n != nil && imported > 0 && imported <= len(blocks) {
				tail := blocks[imported-1]
				n.NotifyBlockImported(tail.Hash(), tail.TxHash())
			}
			continue
		}
		// Notify the engine about the imported range tail. Import paths no longer
		// touch the canonical table (commit-authority-only), so a catching-up
		// node advances its committed head exclusively via the header-embedded
		// CommitQC processed by NotifyBlockImported; the commit walk back-fills
		// the whole imported range from the tail block's QC.
		if n := s.cfg.blockImportNotifier; n != nil {
			tail := blocks[len(blocks)-1]
			n.NotifyBlockImported(tail.Hash(), tail.TxHash())
		}
		var newHeadNum uint64
		if newHead := currentBlockNumber(s.cfg.chain); newHead != nil {
			newHeadNum = newHead.Uint64()
		}
		log.Info("hotstuff catch-up: imported range",
			"fetched", len(blocks), "newHead", newHeadNum, "authorized", authorized)
		if heldTail {
			// The rest waits for an anchor; asking the next peer for the
			// same range would only refill the tail.
			return true, false
		}
		// A response that ended below the round's end (one peer's stored
		// chain, or the lagging side of an equal-height fork) keeps going
		// while another peer claims more; the next peer gets the same range,
		// so a winning sibling at the start height is still included.
		if last := blocks[len(blocks)-1].Number64().Uint64(); s.catchUpCanExtend(peers[i+1:], last, highest) {
			progressed, reached = true, last
			log.Info("hotstuff catch-up: range served a prefix, asking the next peer",
				"reached", reached, "to", highest)
			continue
		}
		return true, false
	}
	if progressed || heldOnly || s.catchUpOwnHead && !sawUnknownAncestor {
		return true, false
	}
	// Every peer failed. Only a consistent unknown-ancestor is fixable by
	// reaching one block deeper; anything else ends the round (the next tick
	// retries from scratch).
	return !sawUnknownAncestor, len(peers) > 0 && rejected == len(peers)
}

// isOwnHead reports whether b is the current committed head.
func (s *Service) isOwnHead(b block.IBlock) bool {
	head := s.cfg.chain.CurrentBlock()
	return b != nil && head != nil && b.Hash() == head.Hash()
}

// HeightBehind reports how many blocks the local head trails the best peer,
// or 0 when synced, ahead, or no peer height is known yet. It is the block-
// production sync-gate signal for the HotStuff service (hotstuff.BlockFetcher):
// a validator this far behind must catch up before producing, or it builds on a
// stale head and self-forks. Uses the same BestPeers height source as CatchUp.
func (s *Service) HeightBehind() uint64 {
	self := currentBlockNumber(s.cfg.chain)
	highest, peers := s.cfg.p2p.Peers().BestPeers(5, self)
	if highest == nil || len(peers) == 0 || highest.Cmp(self) <= 0 {
		return 0
	}
	return highest.Uint64() - self.Uint64()
}

// catchUpTick triggers a height-based catch-up if we lag peers. Gated to
// leader-driven (HotStuff) chains, which register a block import notifier;
// classic chains rely on InitialSync's resyncIfBehind. CatchUp self-guards
// against concurrent runs and is a no-op when we are not behind.
func (s *Service) catchUpTick() {
	if s.cfg.blockImportNotifier == nil {
		return
	}
	s.observeSyncMode(false) // S5 time sample (no-op with the pipeline off)
	s.CatchUp()
}

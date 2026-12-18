// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 item 1, the restarted leader of its start view on profile 1. A member
// that restarts in view v, which it leads and has not timed out in, may
// already be bound to a block h in v: its journalled proposal (LastVotedView
// == v) or the seal reservation of a block that left it before the crash
// (SealReservedView == v). The propose gate then refuses any fresh block for
// v, so without this the view could only time out on its timer. If h is
// held locally and still proposable, the member re-pushes h and re-emits
// Proposal(v, h) through the ordinary propose path (same signature: BLS is
// deterministic); otherwise it announces v with a Timeout at once. A member
// bound to nothing in v proposes as before.

package hotstuff

import (
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// StartViewBlock is the block a restarted leader is bound to in its start
// view, as this node's chain holds it.
type StartViewBlock struct {
	Hash       types.Hash
	ParentHash types.Hash
	HeaderView ViewNumber // the view in the header's profile-1 extra
}

// StartViewBinding returns the block this member was bound to in view when
// it started, on profile 1: the Round-1 commitment in view the journal
// restored (its proposal), else the seal reservation for view it restored.
// Only the restored binding counts: a block proposed or reserved by this
// process after the start is live work, never re-proposed or timed out
// here. False when it is bound to nothing in view, and always off profile 1.
func (e *ConsensusEngine) StartViewBinding(view ViewNumber) (types.Hash, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.startViewBindingLocked(view)
}

func (e *ConsensusEngine) startViewBindingLocked(view ViewNumber) (types.Hash, bool) {
	if !e.profile1() || view == 0 {
		return types.Hash{}, false
	}
	if e.restoredVotedView == view {
		return e.restoredVotedHash, true
	}
	if e.restoredReservedView == view {
		return e.restoredReservedHash, true
	}
	return types.Hash{}, false
}

// restartReproposalRefusedLocked reports why the restarted leader of view
// may not re-propose bound, the block it is bound to in view, or "" when it
// may. held is bound as the chain holds it (nil: not held). The header
// checks are the AM38 item 6 rule onBlockReady applies, and the miner's
// ReproposalSuperseded with it: justify.view < header.view <= view on the
// lock read now, the header view led by this leader. The parent must be the
// lock's block, as every voter's extendsJustify requires. Caller must hold
// e.mu.
func (e *ConsensusEngine) restartReproposalRefusedLocked(view ViewNumber, bound types.Hash, held *StartViewBlock) string {
	if held == nil || held.Hash != bound {
		return "block_not_held"
	}
	lock := e.roundState.LockedQC()
	if bound == lock.BlockHash {
		return "lock_on_block"
	}
	if held.HeaderView <= lock.View {
		return "lock_past_header_view"
	}
	if held.HeaderView > view || !e.profile1SameProposer(held.HeaderView, view) {
		return "not_own_block"
	}
	if lock.BlockHash != (types.Hash{}) && held.ParentHash != lock.BlockHash {
		return "parent_not_lock"
	}
	if r := e.productionRefusedBlockLocked(view, bound); r != "" {
		return r
	}
	return ""
}

// AnnounceStartViewWith is AnnounceStartView for a service that can read
// the block a restarted leader is bound to in view (StartViewBinding): held
// is that block as the chain holds it, nil when it is not held. For the
// leader of view that has not timed out in it and has not proposed in it
// since the start:
//   - bound to a block that may still be proposed: repropose (the header
//     view is re-seeded for onBlockReady; the caller re-checks the decision
//     with CheckStartViewReproposal, re-pushes the block, and proposes it
//     with ProposeStartViewBlock, which re-checks it once more under the
//     same lock hold as the proposal);
//   - bound to a block that is not held or no longer proposable, or holding
//     a restored seal reservation for a later view (no block may be
//     proposed in view): Timeout(view) at once;
//   - bound to nothing: nothing, its proposal announces the view.
//
// A leader that has proposed in view since the start gets nothing either.
// Every other member announces as on leaving catch-up. The view is acted in
// once (caughtUpView), whichever of this and OnCaughtUp runs first. sent
// reports whether a Timeout was sent.
func (e *ConsensusEngine) AnnounceStartViewWith(view ViewNumber, held *StartViewBlock) (sent, repropose bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	if !e.isMember() || e.roundState.CurrentView() != view || e.caughtUpView == view {
		return false, false, nil
	}
	if !e.roundState.TimedOutInView(view) && e.isLeader(e.myIndex, view, e.validatorSet()) {
		if e.roundState.Phase() != PhaseWaitingForProposal {
			// The view timer is back at the base timeout, as
			// announceViewLocked re-arms it on every other route (AM42 (a)).
			e.rearmBase(view)
			log.Info("hotstuff: leading the start view and already proposed in it; no Timeout (AM42)", "view", view)
			return false, false, nil
		}
		bound, ok := e.startViewBindingLocked(view)
		var reason string
		switch {
		case ok:
			reason = e.restartReproposalRefusedLocked(view, bound, held)
		case e.profile1() && e.restoredReservedView > view:
			reason = "sealed_view_reserved_later"
		default:
			log.Info("hotstuff: leading the start view; its proposal announces it, no Timeout (AM42)", "view", view)
			return false, false, nil
		}
		e.caughtUpView = view
		if reason == "" {
			// The in-memory header-view record died with the process;
			// onBlockReady needs it to accept the block as this leader's own.
			e.noteProfile1Header(bound, held.HeaderView, held.ParentHash)
			e.rearmBase(view) // AM42 (a), as announceViewLocked does
			log.Info("hotstuff: restarted leader re-proposing its block for the start view (AM42)",
				"view", view, "block", bound.Hex()[:12], "headerView", held.HeaderView)
			return false, true, nil
		}
		// It may sign no other block in view; it gives the view up now
		// instead of after its timer. A Timeout ends its own vote in view
		// (E7a), which it would not cast again anyway. Sent directly:
		// announceViewLocked sends none after a vote in view, and a
		// journalled proposal is one.
		log.Warn("hotstuff: restarted leader cannot propose in the start view; announcing it with a Timeout (AM42)",
			"view", view, "block", bound.Hex()[:12], "reason", reason)
		return true, false, e.sendTimeout(view, timeoutCauseRestart)
	}
	e.caughtUpView = view
	sent, err = e.announceViewLocked(view, timeoutCauseRestart)
	return sent, false, err
}

// settleStartViewReproposalLocked re-takes, at the moment it is acted on,
// the decision AnnounceStartViewWith made to re-propose held in view: the
// engine lock was released in between, and a QC, a TC, a Timeout HighQC or
// this member's own Timeout may have moved things since. ok reports whether
// the re-proposal may still go ahead, timedOut whether Timeout(view) was
// sent instead:
//   - view no longer current, or this member timed out in it, or it is no
//     longer waiting for a proposal there: false, false, nothing is sent
//     (never a block in a later view);
//   - the bound block is no longer proposable (restartReproposalRefusedLocked:
//     the lock or its block moved so the block's parent is no longer the
//     lock's block, the lock reached the header view, a production refusal):
//     false, true, and Timeout(view) is sent (timedOut stays true when the
//     send fails: the Timeout may already be signed);
//   - otherwise true, false.
//
// It never builds or signs a block. Caller must hold e.mu.
func (e *ConsensusEngine) settleStartViewReproposalLocked(view ViewNumber, held *StartViewBlock) (ok, timedOut bool, err error) {
	if !e.isMember() || e.roundState.CurrentView() != view || e.roundState.TimedOutInView(view) ||
		e.roundState.Phase() != PhaseWaitingForProposal {
		return false, false, nil
	}
	bound, bok := e.startViewBindingLocked(view)
	if !bok || held == nil {
		return false, false, nil
	}
	if reason := e.restartReproposalRefusedLocked(view, bound, held); reason != "" {
		log.Warn("hotstuff: restarted leader's block no longer proposable in the start view; announcing it with a Timeout (AM42)",
			"view", view, "block", bound.Hex()[:12], "reason", reason)
		return false, true, e.sendTimeout(view, timeoutCauseRestart)
	}
	return true, false, nil
}

// CheckStartViewReproposal is settleStartViewReproposalLocked for the
// service, before it re-pushes the block.
func (e *ConsensusEngine) CheckStartViewReproposal(view ViewNumber, held *StartViewBlock) (ok, timedOut bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.settleStartViewReproposalLocked(view, held)
}

// ProposeStartViewBlock hands held, the block a restarted leader re-proposes
// in view, to the propose path (onBlockReady) under the same hold of e.mu
// that re-checks the decision (settleStartViewReproposalLocked), so nothing
// can move the view, the lock or the phase between the check and the
// proposal. onBlockReady's stale-parent check passes this node's own blocks
// (their parent is not in importedParents); restartReproposalRefusedLocked's
// parent_not_lock covers that here, and its lock_past_header_view keeps
// onBlockReady's header-view drop (and its rebuild request) from being
// reached.
//
// acted reports whether anything left for view: the block handed to
// onBlockReady, or Timeout(view) sent by the re-check. It is false only when
// the re-check sent nothing (the view moved, this member timed out in it or
// it is no longer waiting for a proposal there).
func (e *ConsensusEngine) ProposeStartViewBlock(view ViewNumber, held *StartViewBlock, txRootHash types.Hash) (acted bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ok, timedOut, err := e.settleStartViewReproposalLocked(view, held)
	if err != nil || !ok {
		return timedOut, err
	}
	return true, e.onBlockReady(held.Hash, txRootHash)
}

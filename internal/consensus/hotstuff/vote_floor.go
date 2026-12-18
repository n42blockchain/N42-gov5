// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM43 vote floor. A validator that starts without its consensus journal
// casts no vote and makes no proposal in a view at or below its floor. The
// floor comes from the operator (--consensus.vote-floor) or, on profile 1,
// from V14-1 signed view reports (VAT(N0), view_report_service.go). Until one
// of them gives it, the node abstains -- it sends Timeouts, never votes or
// proposes. The floor is journalled, so a restart keeps it.

package hotstuff

import (
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// StartNoJournalAbstain puts the engine in the AM43 "no journal, no operator
// floor" state: no Round-1 vote, no CommitVote and no proposal, Timeouts
// only, until the node is restarted with --consensus.vote-floor. Must only
// be called before the engine starts processing events.
func (e *ConsensusEngine) StartNoJournalAbstain() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.voteFloor > 0 {
		return // a floor is already set (journal); nothing to abstain for
	}
	e.floorPending = true
	log.Warn("journal missing, no floor source, abstaining",
		"detail", "Timeouts only, no votes, no proposals, until 2f+1 signed view reports give the floor (V14-1, profile 1) or a restart with --consensus.vote-floor <view> (AM43)")
}

// RestoreVoteFloor reinstates a journalled floor (AM43): an established
// floor, or an abstention still in force at the crash. Never lowers the
// current floor. Must only be called before the engine starts processing
// events.
func (e *ConsensusEngine) RestoreVoteFloor(floor ViewNumber, pending bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if floor > e.voteFloor {
		e.voteFloor = floor
	}
	e.journalFloor = max(e.journalFloor, floor)
	if e.voteFloor > 0 {
		e.floorPending = false
		return
	}
	if pending {
		e.floorPending = true
	}
}

// SetOperatorVoteFloor applies the operator floor (AM43 rule 7): this key
// signed nothing above floor (zero: it never signed). It sets the floor
// directly, ends an abstention, and never lowers a floor already held (from
// a journal). Must only be called before the engine starts processing events.
func (e *ConsensusEngine) SetOperatorVoteFloor(floor ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if floor > e.voteFloor {
		e.voteFloor = floor
	}
	if floor > e.operatorFloor {
		e.operatorFloor = floor
	}
	e.floorPending = false
}

// VoteFloor returns the AM43 floor and whether the node is abstaining
// (journal missing, no operator floor).
func (e *ConsensusEngine) VoteFloor() (ViewNumber, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.voteFloor, e.floorPending
}

// ProductionRefused reports why this member may not build, seal or push a
// block for view, or "" when it may. On profile 1 a block for view is the
// leader's Round-1 commitment in view (the proposal is signed over the vote
// message), so a member that may not vote in view -- AM43 abstention, a view
// at or below the vote floor, or E7a (its own Timeout(view) already sent) --
// must not produce it either, nor may a member whose entry into view could
// not be journalled (AM38 item 9; a restart could restore below view and
// propose a second block in it): a sealed block that is pushed but never
// proposed is still a valid block of view's leader, and peers would import
// it and could propose it. Always "" on other chains.
func (e *ConsensusEngine) ProductionRefused(view ViewNumber) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.productionRefusedLocked(view)
}

// ProductionRefusedForBlock is ProductionRefused for a known block: the
// sealed block blockHash whose header names view. It differs only in the
// Round-1 commitment check below: the block this member already committed
// to in view (its journalled proposal, restored after a restart) is still
// allowed -- a re-push or a re-proposal of the same block -- and any other
// block for view is refused.
func (e *ConsensusEngine) ProductionRefusedForBlock(view ViewNumber, blockHash types.Hash) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.productionRefusedBlockLocked(view, blockHash)
}

// productionRefusedLocked is ProductionRefused with e.mu held: the block is
// not known yet (trigger, speculative build, retry), so any Round-1
// commitment this member holds in view refuses it.
func (e *ConsensusEngine) productionRefusedLocked(view ViewNumber) string {
	return e.productionRefusedBlockLocked(view, types.Hash{})
}

// productionRefusedBlockLocked is ProductionRefusedForBlock with e.mu held.
// A zero blockHash means "block not known yet".
//
// already_voted_view: on profile 1 the leader's block for view is its
// Round-1 commitment in view, so a member holding a Round-1 vote in view
// (its own proposal, or one restored from the journal by
// RestoreVoteCommitments) must not produce a different block for it: a
// restart that restores into a view this node already proposed in would
// otherwise rebuild, seal, push and propose a second block for the view.
// In the ordinary flow no production stage runs for view after the vote:
// trigger and seal precede the proposal (the self-vote), the push gate
// runs before NotifyBlockSealed, retryLeaderBuild needs
// PhaseWaitingForProposal and the speculative build is for view+1. The
// same block is still allowed so a re-push of it is not refused.
func (e *ConsensusEngine) productionRefusedBlockLocked(view ViewNumber, blockHash types.Hash) string {
	if !e.profile1() {
		return ""
	}
	switch {
	case view != 0 && view == e.entryJournalFailedView:
		return "view_journal_failed"
	case e.roundState.TimedOutInView(view):
		return "timed_out_view"
	case e.floorPending:
		return "no_journal_abstain"
	case view <= e.voteFloor:
		return "vote_floor"
	}
	if voted, ok := e.roundState.VotedHashInView(view); ok && (blockHash == (types.Hash{}) || blockHash != voted) {
		return "already_voted_view"
	}
	// sealed_view_reserved: a block for view (or a later view) already left
	// this node (the push gate journalled it, reserveSealedBlock), possibly
	// before a crash that lost the proposal. Only that same block may still
	// be pushed or proposed for view.
	if r := e.sealReservedView; r != 0 && (view < r || view == r && blockHash != e.sealReservedHash) {
		return "sealed_view_reserved"
	}
	return ""
}

// ReserveSealedBlock is the push gate's engine step on profile 1: it judges
// the sealed block blockHash for view (productionRefusedBlockLocked) and,
// when allowed, durably reserves (view, blockHash) in the consensus journal
// BEFORE the block is written or pushed, so a restart never seals a second
// block for view even if it crashed before proposing. It returns the refusal
// reason, or "" when the block may leave the node. Re-reserving the same
// block writes nothing. Always "" on other chains.
func (e *ConsensusEngine) ReserveSealedBlock(view ViewNumber, blockHash types.Hash) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	if !e.profile1() {
		return ""
	}
	if reason := e.productionRefusedBlockLocked(view, blockHash); reason != "" {
		return reason
	}
	if view == e.sealReservedView && blockHash == e.sealReservedHash {
		return ""
	}
	if e.voteJournal != nil && e.isMember() {
		st := e.snapshotState()
		st.SealReservedView, st.SealReservedHash = view, blockHash
		if err := e.voteJournal.JournalVote(st); err != nil {
			log.Error("hotstuff: not releasing a sealed block, could not journal its view reservation",
				"view", view, "block", blockHash.Hex()[:12], "err", err)
			return "seal_reservation_failed"
		}
	}
	e.sealReservedView, e.sealReservedHash = view, blockHash
	return ""
}

// RedirectSealReservation is the push gate of the miner's kept-sibling path
// on profile 1. The push gate reserved (view, from) for a freshly sealed
// block; the miner then suppressed that block before writing or pushing it
// and re-proposes kept instead, the first block it sealed on the same parent.
// The proposal is made in view, so the reservation must name kept: without
// this, the propose gate refuses kept (sealed_view_reserved) and the view can
// only time out. The move is journalled before kept is re-pushed, so a
// restart still releases no other block for view.
//
// It moves the reservation only while it is still exactly (view, from): from
// never left the node, which the miner guarantees by calling this before any
// write or push of from. Any other reservation means a block for view (or a
// later view) may already have left, and the move is refused. The other
// production refusals for view apply as for any push, and a journalled
// Round-1 commitment in view to a block other than kept refuses it. Returns
// the refusal reason, or "" when kept may be re-pushed and proposed. Always
// "" on other chains.
func (e *ConsensusEngine) RedirectSealReservation(view ViewNumber, from, kept types.Hash) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	if !e.profile1() {
		return ""
	}
	if view == e.sealReservedView && kept == e.sealReservedHash {
		return ""
	}
	if view != e.sealReservedView || from != e.sealReservedHash {
		return "sealed_view_reserved"
	}
	if reason := e.productionRefusedBlockLocked(view, from); reason != "" {
		return reason
	}
	if voted, ok := e.roundState.VotedHashInView(view); ok && voted != kept {
		return "already_voted_view"
	}
	if e.voteJournal != nil && e.isMember() {
		st := e.snapshotState()
		st.SealReservedView, st.SealReservedHash = view, kept
		if err := e.voteJournal.JournalVote(st); err != nil {
			log.Error("hotstuff: not re-proposing a kept block, could not journal its view reservation",
				"view", view, "block", kept.Hex()[:12], "err", err)
			return "seal_reservation_failed"
		}
	}
	e.sealReservedHash = kept
	return ""
}

// RestoreSealReservation reinstates the journalled seal reservation after a
// restart. Never lowers it. Must only be called before the engine starts
// processing events.
func (e *ConsensusEngine) RestoreSealReservation(view ViewNumber, blockHash types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if view > e.sealReservedView {
		e.sealReservedView, e.sealReservedHash = view, blockHash
	}
	if view > e.restoredReservedView {
		e.restoredReservedView, e.restoredReservedHash = view, blockHash
	}
}

// noteProductionRefused logs and counts one refused production step for view
// (stage: trigger, speculative, seal or push).
func noteProductionRefused(view ViewNumber, reason, stage string) {
	metricProductionRefused(reason, stage).Inc()
	log.Warn("hotstuff: not producing a block for a view this member may not vote in (profile 1)",
		"view", view, "reason", reason, "stage", stage)
}

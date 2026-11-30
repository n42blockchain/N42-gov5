// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM43 vote floor (interim rule). A validator that starts without its
// consensus journal votes only when the operator gives --consensus.vote-floor:
// the floor is that value, and the node casts no vote and makes no proposal
// in a view at or below it. Without the flag it abstains -- it sends
// Timeouts, never votes or proposes. The floor is journalled, so a restart
// keeps it. Learning the floor from the network (W0) waits for a signed,
// non-replayable status extension; gossip reports are replayable.

package hotstuff

import (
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
		"detail", "Timeouts only, no votes, no proposals; restart with --consensus.vote-floor <view> (AM43)")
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

// productionRefusedLocked is ProductionRefused with e.mu held.
func (e *ConsensusEngine) productionRefusedLocked(view ViewNumber) string {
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
	return ""
}

// noteProductionRefused logs and counts one refused production step for view
// (stage: trigger, speculative, seal or push).
func noteProductionRefused(view ViewNumber, reason, stage string) {
	metricProductionRefused(reason, stage).Inc()
	log.Warn("hotstuff: not producing a block for a view this member may not vote in (profile 1)",
		"view", view, "reason", reason, "stage", stage)
}

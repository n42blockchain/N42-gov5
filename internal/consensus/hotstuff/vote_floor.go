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

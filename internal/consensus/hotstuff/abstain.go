// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Ruling 52 (h): how the abstention of a profile-1 member without a vote record
// ends.
//
// While it abstains the member signs nothing at all: no vote, no Timeout, no
// NewView, no view report, no proposal. It may have forgotten a lock, and a
// Timeout that hides that lock stays valid after the member is sound again. It
// still follows the chain and asks for certificates.
//
// A floor collected from view reports does not end the abstention. It ends once
// this member holds, durably and on its own chain, the block of a CommitQC of a
// view above that floor. Every lock that the key may have forgotten is then
// behind a committed block. The CommitQC becomes the lock, and the end is
// written in the same record. A restart before that begins anew; the record
// keeps the collected floor only as the least value of an operator floor.
//
// A floor from the operator ends the abstention at the start, without a commit:
// if a quorum lost its records, nobody could make one. The lock of such a member
// comes from its record, which names only locks whose block is held here
// (persistableLock), so there is no block to wait for.

package hotstuff

import (
	"errors"

	"github.com/n42blockchain/N42/log"
)

// errAbstaining is returned by signLocked while a profile-1 member abstains.
var errAbstaining = errors.New("hotstuff: abstaining, nothing is signed (ruling 52 h)")

// silentLocked reports whether this member signs nothing because it abstains.
// Caller must hold e.mu.
func (e *ConsensusEngine) silentLocked() bool { return e.floorPending && e.profile1() }

// restoreLeastFloor takes up the least operator floor of the record. Must only
// be called before the engine starts processing events.
func (e *ConsensusEngine) restoreLeastFloor(floor ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.leastFloor = max(e.leastFloor, floor)
}

// noteViewReporters keeps the number of members seen in one round of view
// reports, for the log of a member that waits.
func (e *ConsensusEngine) noteViewReporters(n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.collectedFloor == 0 {
		e.reportersSeen = n
	}
}

// silentTimeoutLocked is what is left of sendTimeout while this member
// abstains: the timer goes on, missing certificates are asked for, and a TC
// that the others made possible is formed. Caller must hold e.mu.
func (e *ConsensusEngine) silentTimeoutLocked(view ViewNumber, cause string) error {
	if e.collectedFloor == 0 {
		log.Warn("abstaining, waiting for view reports of a quorum of other members; operator floor possible",
			"seen", e.reportersSeen, "view", view)
	} else {
		log.Warn("abstaining, waiting for a commit above the collected floor; operator floor possible",
			"floor", e.collectedFloor, "seen", e.reportersSeen, "view", view, "committedQCView", e.roundState.LastCommittedQC().View)
	}
	e.rearmBase(view)
	e.noteOwnTimeout(view, cause)
	e.fetchWithheldBlocksLocked()
	if e.timeoutCollector != nil && e.timeoutCollector.HasQuorum(e.validatorSet().QuorumSize()) {
		return e.tryFormTCAndAdvance(view, e.viewAfterTC(view))
	}
	return nil
}

// tryEndAbstentionLocked ends the abstention if the condition holds now, against
// the highest floor collected so far. It runs after every event, not while a
// certificate is being adopted, because an adoption can still be undone. If the
// record cannot be written the member goes on abstaining. Caller must hold e.mu.
func (e *ConsensusEngine) tryEndAbstentionLocked() {
	if !e.silentLocked() || e.collectedFloor == 0 || e.voteJournal == nil || e.restoreHalt != nil {
		return
	}
	commit := e.persistableCommitted() // the highest one whose block is on the own chain
	if commit.View <= e.collectedFloor {
		return
	}
	// A higher lock stays: it only makes this member refuse more.
	e.roundState.UpdateLockedQC(&commit)
	prevFloor := e.voteFloor
	e.voteFloor, e.floorPending = max(e.voteFloor, e.collectedFloor), false
	st := e.snapshotState()
	st.endsAbstention = true
	if err := e.voteJournal.JournalVote(st); err != nil {
		e.voteFloor, e.floorPending = prevFloor, true
		log.Error("hotstuff: the end of the abstention is not journalled, still abstaining", "floor", e.collectedFloor, "commitView", commit.View, "err", err)
		return
	}
	log.Warn("hotstuff: abstention ended by a commit above the collected floor (ruling 52 h)",
		"floor", e.voteFloor, "commitView", commit.View, "block", commit.BlockHash, "lockedQCView", e.roundState.LockedQC().View, "view", e.roundState.CurrentView())
}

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
// keeps the collected floor as the least value of any later one.
//
// The end takes two steps in a running node. The commit asks for it; the service
// gives the engine every message that has arrived by then (arrived.go); then the
// engine ends it, if the commit is still above the floor. Nothing is signed or
// written as ended in between. The floor at the end covers every view shown while
// the member abstained, by two things only: a verified certificate, whose lock
// counts by the usual rules, and a message this member signed itself, which is
// from before the loss. A Vote, CommitVote or Proposal of its own also has to lie
// below the commit: the proposer's own votes stay in its collectors, so that the
// Proposal is the only trace of them. The view that another member claims shows
// nothing.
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
			"floor", max(e.collectedFloor, e.leastFloor), "seen", e.reportersSeen, "view", view, "committedQCView", e.roundState.LastCommittedQC().View)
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
// the highest floor collected so far or kept in the record. It runs after every
// event, not while a certificate is being adopted, because an adoption can still
// be undone. If the record cannot be written the member goes on abstaining.
// Caller must hold e.mu.
func (e *ConsensusEngine) tryEndAbstentionLocked() {
	if !e.silentLocked() || e.collectedFloor == 0 || e.voteJournal == nil || e.restoreHalt != nil {
		return
	}
	commit := e.persistableCommitted() // the highest one whose block is on the own chain
	known := max(e.collectedFloor, e.leastFloor)
	// A CommitQC may be the lock only: one restored from the record, or one whose
	// commit output was dropped.
	if lock := e.roundState.LockedQC(); lock.View > max(commit.View, known) && !e.commitUnplaced(lock) && e.adoptedCommitQC(lock) {
		commit = lock.Clone()
	}
	if commit.View <= known {
		return
	}
	if e.endGate != nil && !e.arrivedTaken {
		if !e.endAsked {
			e.endAsked, e.askedFrom = true, e.reportsFrom
			e.endGate()
		}
		return
	}
	// A higher lock stays: it only makes this member refuse more.
	e.roundState.UpdateLockedQC(&commit)
	e.raisePersistedLock(&commit) // its block is placed; it is in the record of the end
	prevFloor := e.voteFloor
	// The floor covers every view this member has been in while it abstained, so
	// it gives no vote in the present one. By that the merge knows it from an
	// older one: no snapshot taken before the end brings the abstention back.
	e.voteFloor = max(e.voteFloor, known, e.shownFloor, e.roundState.CurrentView(), e.journalledEntryView, JournalEnter(e.snapshotState(), e.enterRuleLocked()))
	e.floorPending = false
	st := e.snapshotState()
	st.endsAbstention = true // also if the record names a view this member does not know of
	if err := e.voteJournal.JournalVote(st); err != nil {
		e.voteFloor, e.floorPending = prevFloor, true
		log.Error("hotstuff: the end of the abstention is not journalled, still abstaining", "floor", known, "commitView", commit.View, "err", err)
		return
	}
	log.Warn("hotstuff: abstention ended by a commit above the collected floor (ruling 52 h)",
		"collected", known, "floor", e.voteFloor, "commitView", commit.View, "block", commit.BlockHash, "lockedQCView", e.roundState.LockedQC().View, "view", e.roundState.CurrentView())
}

// setAbstentionGate makes every end of an abstention wait for the answer of the
// service (answerAbstentionGate). ask is called with e.mu held and must not
// block. Without a gate nothing waits outside the engine. Must only be called
// before the engine starts processing events.
func (e *ConsensusEngine) setAbstentionGate(ask func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.endGate = ask
}

// answerAbstentionGate tries the end again after the service gave this engine all
// that had arrived; shown is the highest view the certificates in it show. With
// ok false, or if a message was lost since the question, the member goes on
// abstaining, and the next event asks again.
func (e *ConsensusEngine) answerAbstentionGate(ok bool, shown ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.endAsked = false
	e.shownFloor = max(e.shownFloor, shown)
	e.writeLeastFloorLocked()
	if !ok || e.askedFrom != e.reportsFrom {
		return
	}
	e.arrivedTaken = true
	defer func() { e.arrivedTaken = false }()
	e.tryEndAbstentionLocked()
}

// dropCollectedFloor is called when a message was lost unchecked while this member
// abstains. A round of view reports begun before that gives no floor any more. The
// floor dropped stays a least value of the next one, in the record too, and what was
// shown stays covered. It reports whether this costs a round: a second loss before
// the next round begins does not.
func (e *ConsensusEngine) dropCollectedFloor() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.silentLocked() || !e.roundBegun && e.collectedFloor == 0 {
		return false
	}
	e.leastFloor = max(e.leastFloor, e.collectedFloor)
	e.collectedFloor, e.roundBegun = 0, false
	e.reportsFrom++
	return true
}

// beginReportRound is called before a round of view reports draws its nonce; from
// goes with the floor it gives. needed is false when a floor is collected already,
// or the member does not abstain.
func (e *ConsensusEngine) beginReportRound() (from uint64, needed bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.floorPending || e.collectedFloor != 0 {
		return 0, false
	}
	e.roundBegun = true
	return e.reportsFrom, true
}

// knownToAbstention returns the highest view that this member is in or can enter
// by what it holds, and the view of its lock.
func (e *ConsensusEngine) knownToAbstention() (view, lock ViewNumber, rule EnterRule) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rule = e.enterRuleLocked()
	view = max(e.shownFloor, e.roundState.CurrentView(), e.journalledEntryView, JournalEnter(e.snapshotState(), rule))
	return view, e.roundState.LockedQC().View, rule
}

// noteShown raises the floor of the end to a view that a verified certificate is
// of or leads to.
func (e *ConsensusEngine) noteShown(view ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.noteShownLocked(view)
}

// noteShownLocked is noteShown. Caller must hold e.mu.
func (e *ConsensusEngine) noteShownLocked(view ViewNumber) {
	if e.silentLocked() {
		e.shownFloor = max(e.shownFloor, view)
	}
}

// noteOwnSigned takes in a message with this member's own signature, which the
// caller verified.
func (e *ConsensusEngine) noteOwnSigned(msg *ConsensusMsg) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.noteOwnSignedLocked(msg)
}

// noteOwnMessageLocked is noteOwnSignedLocked for a message that nobody has
// checked yet. Caller must hold e.mu.
func (e *ConsensusEngine) noteOwnMessageLocked(msg *ConsensusMsg) {
	if !e.silentLocked() || !e.isMember() {
		return
	}
	if i, ok := messageSenderIndex(msg); ok && i == e.myIndex && e.verifySender(msg) == nil {
		e.noteOwnSignedLocked(msg)
	}
}

// noteOwnSignedLocked raises the floor to the view of a message that this member
// signed before its record was lost. A Vote, CommitVote or Proposal raises the view
// that the commit must be above as well; the record keeps that. Caller must hold e.mu.
func (e *ConsensusEngine) noteOwnSignedLocked(msg *ConsensusMsg) {
	view := messageView(*msg)
	if !e.silentLocked() {
		return
	}
	e.shownFloor = max(e.shownFloor, view)
	voted := msg.Type == MsgVote || msg.Type == MsgCommitVote || msg.Type == MsgProposal
	if voted && view > max(e.collectedFloor, e.leastFloor) {
		e.leastFloor, e.leastUnwritten = view, true
		log.Warn("hotstuff: an own vote from before this record; the abstention ends with a commit above it", "view", view, "type", msg.Type)
	}
	e.writeLeastFloorLocked()
}

// writeLeastFloorLocked puts the view of an own vote into the record. After a
// failure the next own message or the next mark tries again. Caller must hold e.mu.
func (e *ConsensusEngine) writeLeastFloorLocked() {
	if !e.leastUnwritten || e.voteJournal == nil || !e.silentLocked() {
		return
	}
	if err := e.voteJournal.JournalVote(e.snapshotState()); err != nil {
		log.Error("hotstuff: the view of an own vote is not in the record yet", "view", e.leastFloor, "err", err)
		return
	}
	e.leastUnwritten = false
}

// adoptedCommitQC reports whether the adopted certificate qc is a CommitQC. It
// is asked after every event, so it pays no pairing for a certificate that was
// verified before, in either domain. Caller must hold e.mu.
func (e *ConsensusEngine) adoptedCommitQC(qc *QuorumCertificate) bool {
	vs, exact := e.exactSetForViewLocked(qc.View)
	return exact && !e.certCache.qcCached(qc, vs, e.voteSigningMessage(qc.View, qc.BlockHash)) && e.verifyCommitQCWithSet(qc, vs) == nil
}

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
// A floor is collected from view reports only in a start with
// --consensus.floor-from-reports; without it the operator gives one. A collected
// floor does not end the abstention. It ends once this member holds, durably and on its own chain, the block of a CommitQC of a
// view above that floor. Every lock that the key may have forgotten is then
// behind a committed block. The CommitQC becomes the lock, and the end is
// written in the same record. A restart before that begins anew; the record
// keeps the collected floor as the least value of any later one.
//
// The end takes two steps in a running node. The commit asks for it; the service
// gives the engine every message that has arrived by then (arrived.go); then the
// engine ends it, if the commit is still above the floor. Nothing is signed or
// written as ended in between. The block of a commit may come after later commits, so
// each commit is kept for its block. The floor at the end covers every view shown while
// the member abstained, by two things only: a verified certificate, whose lock
// counts by the usual rules, and a message with this member's own signature. The
// view of the latter also has to lie below the commit (own_heard.go). The view that
// another member claims shows nothing.
//
// A floor F > 0 from the operator does not end it either: it says where the key
// may have signed, not what it was locked on. It needs no reports, and the
// record says that it was given, so after a restart, with or without the flag,
// a commit above it still ends the abstention. If reports give a floor too, the
// higher one counts. Floor 0 says that the key never signed; it ends the
// abstention at the start.
//
// While this member is halted, or has found commits on two chains, nothing ends it.
//
// If a message is lost unchecked, a collected floor does not count any more: the
// member needs one from a round of view reports begun after that, or from the
// operator, never lower than the one before. A floor from the operator is above all
// that the key may have signed, so a lost message of anybody else shows nothing that it
// needs. It stops counting only if the message names this member's key and no copy of it
// may come any more (arrived.go). The operator then works it out anew and starts the
// member with it. The record keeps this too.
//
// A member whose record has left genesis but shows no signature of its key, no
// floor and no ended abstention abstains in the same way (abstainUnsigned).

package hotstuff

import (
	"cmp"
	"errors"
	"slices"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// errAbstaining is returned by signLocked while a profile-1 member abstains.
var errAbstaining = errors.New("hotstuff: abstaining, nothing is signed (ruling 52 h)")

// errEndHalfWritten: with a separate vote store the end of an abstention reached
// chaindata only. The process signs nothing any more and takes no event.
var errEndHalfWritten = errors.New("hotstuff: the end of the abstention is in one of two stores")

// silentLocked reports whether this member signs nothing because it abstains.
// Caller must hold e.mu.
func (e *ConsensusEngine) silentLocked() bool { return e.floorPending && e.profile1() }

// restoreLeastFloor takes up the least floor of the record, and whether the
// operator gave one, or gave one that a loss barred. Must only be called before
// the engine starts processing events.
func (e *ConsensusEngine) restoreLeastFloor(floor ViewNumber, given, barred bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.leastFloor = max(e.leastFloor, floor)
	e.floorGiven = e.floorGiven || given && floor > 0
	e.floorBarred = barred
}

func (e *ConsensusEngine) setFloorFromReports() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.floorFromReports = true
}

// noteFloorZero puts into the records of this run that floor 0 from the operator
// ended an abstention; the merge keeps it in later ones. Must only be called
// before the engine starts processing events.
func (e *ConsensusEngine) noteFloorZero() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.floorZero = true
}

// hasFloorLocked reports whether this abstaining member has a floor that a
// commit can be above: a collected one of this run, a given one, or the view of an
// own message signed elsewhere. Caller must hold e.mu.
func (e *ConsensusEngine) hasFloorLocked() bool {
	return e.collectedFloor > 0 || e.floorGiven || e.heardFloorLocked()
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
// abstains, or its execution refused a committed block: the timer goes on, missing certificates are asked for, and a TC
// that the others made possible is formed. Caller must hold e.mu.
func (e *ConsensusEngine) silentTimeoutLocked(view ViewNumber, cause string) error {
	if !e.silentLocked() {
		log.Warn("hotstuff: no Timeout is sent, this member's execution refused a committed block", "view", view)
	} else if _, waits := e.ownHeardAboveLocked(); !e.hasFloorLocked() && !e.floorFromReports && waits {
		log.Warn("abstaining: this member waited for a commit above an own message, and a message was lost since; no operator floor ends that wait, this member needs a new data directory",
			"ownMessageView", e.ownHeard.Above, "leastFloor", e.leastFloor, "view", view)
	} else if !e.hasFloorLocked() && !e.floorFromReports {
		log.Warn("abstaining: this member has no vote floor and signs nothing, it needs one from its operator (--consensus.vote-floor)",
			"view", view, "givenFloorBarred", e.floorBarred, "leastFloor", e.leastFloor)
	} else if !e.hasFloorLocked() {
		log.Warn("abstaining, waiting for view reports of a quorum of other members; operator floor possible",
			"seen", e.reportersSeen, "view", view, "givenFloorBarred", e.floorBarred, "leastFloor", e.leastFloor)
	} else {
		log.Warn("abstaining, waiting for a commit above the floor, made by the other members",
			"floor", max(e.collectedFloor, e.leastFloor), "givenByOperator", e.floorGiven, "collected", e.collectedFloor,
			"seen", e.reportersSeen, "view", view, "committedQCView", e.roundState.LastCommittedQC().View)
	}
	e.writeLeastFloorLocked()
	e.rearmBase(view)
	e.noteOwnTimeout(view, cause)
	e.fetchWithheldBlocksLocked()
	if e.timeoutCollector != nil && e.timeoutCollector.HasQuorum(e.validatorSet().QuorumSize()) {
		return e.tryFormTCAndAdvance(view, e.viewAfterTC(view))
	}
	return nil
}

// tryEndAbstentionLocked ends the abstention if the condition holds now, against
// the highest floor collected so far, given or kept in the record. It runs after every
// event, not while a certificate is being adopted, because an adoption can still
// be undone. If the record cannot be written the member goes on abstaining.
// Caller must hold e.mu.
func (e *ConsensusEngine) tryEndAbstentionLocked() {
	e.takeOwnCertLocked()
	if !e.silentLocked() || !e.hasFloorLocked() || e.voteJournal == nil || e.restoreHalt != nil || e.forkedOrHaltedLocked() {
		return
	}
	commit := e.persistableCommitted() // the highest one whose block is on the own chain
	known := max(e.collectedFloor, e.leastFloor)
	// A CommitQC may be the lock only: one restored from the record, or one whose
	// commit output was dropped.
	if lock := e.roundState.LockedQC(); lock.View > max(commit.View, known) && !e.commitUnplaced(lock) && e.adoptedCommitQC(lock) {
		commit = lock.Clone()
	}
	if commit.View <= max(known, e.heldView) {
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
	e.floorPending, e.floorLocked = false, true
	st := e.snapshotState()
	st.endsAbstention = true // also if the record names a view this member does not know of
	if err := e.writeRecord(st); err != nil {
		e.voteFloor, e.floorPending, e.floorLocked = prevFloor, true, false
		if errors.Is(err, errEndHalfWritten) {
			e.restoreHalt = err
			e.pacemaker.Stop()
			log.Error("hotstuff: STOPPED: the end of the abstention is in chaindata, and the write into the vote store failed. "+
				"This process signs nothing any more. Look at the disk, then start this node again", "floor", known, "commitView", commit.View, "err", err)
			return
		}
		log.Error("hotstuff: the end of the abstention is not journalled, still abstaining", "floor", known, "commitView", commit.View, "err", err)
		return
	}
	e.abstentionCommits = nil
	e.noteCommitted(&commit) // the lock may be the only one that knows it
	log.Warn("hotstuff: abstention ended by a commit above the collected or given floor",
		"known", known, "givenByOperator", e.floorGiven, "floor", e.voteFloor, "commitView", commit.View, "block", commit.BlockHash, "lockedQCView", e.roundState.LockedQC().View, "view", e.roundState.CurrentView())
}

// maxAbstentionCommits bounds abstentionCommits. Past it the highest go: the blocks
// of the lowest come first.
const maxAbstentionCommits = 256

// noteAbstentionCommitLocked keeps a verified CommitQC until its block is here, also
// when a later one has come meanwhile. Caller must hold e.mu.
func (e *ConsensusEngine) noteAbstentionCommitLocked(qc *QuorumCertificate) {
	if !e.silentLocked() {
		return
	}
	known := max(e.collectedFloor, e.leastFloor, e.persistedCommitted.View)
	kept := slices.DeleteFunc(e.abstentionCommits, func(c QuorumCertificate) bool { return c.View <= known })
	i, found := slices.BinarySearchFunc(kept, qc.View, func(c QuorumCertificate, v ViewNumber) int { return cmp.Compare(c.View, v) })
	if qc.View > known && !found {
		kept = slices.Insert(kept, i, qc.Clone())
	}
	e.abstentionCommits = kept[:min(len(kept), maxAbstentionCommits)]
}

// placeAbstentionCommitLocked runs at every import notice. The first kept commit above
// the floor whose block is on the own chain becomes the committed QC of the record, which
// tryEndAbstentionLocked asks for. Caller must hold e.mu.
func (e *ConsensusEngine) placeAbstentionCommitLocked() {
	if !e.silentLocked() || !e.hasFloorLocked() || len(e.abstentionCommits) == 0 || e.forkedOrHaltedLocked() {
		return
	}
	var marker uint64
	var present bool
	if e.ch.chain != nil {
		var err error
		if marker, _, present, err = e.readMarker(); err != nil {
			return
		}
	}
	known := max(e.collectedFloor, e.leastFloor, e.persistedCommitted.View)
	for i := range e.abstentionCommits {
		if qc := &e.abstentionCommits[i]; qc.View > known && e.keptCommitPlaced(qc, marker, present) {
			e.raisePersistedCommitted(qc)
			return
		}
	}
}

// keptCommitPlaced reports whether the block of qc is on the own chain. Up to the marker
// the canonical rows say it: a run of blocks can be imported with a notice for its last
// one only, and a block beside the committed chain never counts. Above it the block must
// have been imported here. Caller must hold e.mu.
func (e *ConsensusEngine) keptCommitPlaced(qc *QuorumCertificate, marker uint64, present bool) bool {
	if present {
		if num, _, ok := e.ch.chain.HeaderInfo(qc.BlockHash); ok && num <= marker {
			return e.canonicalAt(qc.BlockHash, num)
		}
	}
	return !e.commitUnplaced(qc)
}

// forkedOrHaltedLocked reports whether verified commits on two chains were found, or
// the service halted this member. Which commit is right is open then, so none ends an
// abstention. The same holds while a halt for a second signer (own_heard.go) is not in
// its file. Caller must hold e.mu.
func (e *ConsensusEngine) forkedOrHaltedLocked() bool {
	return e.ownHeard != nil && e.ownHeard.Halt == ownHaltOrdered || e.ch.forked != (types.Hash{}) || e.safetyHalted != nil && e.safetyHalted()
}

// setSafetyHalted gives the engine the service's answer to whether it is halted. It is
// called with e.mu held and must not block. Must only be called before the engine
// starts processing events.
func (e *ConsensusEngine) setSafetyHalted(halted func() bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.safetyHalted = halted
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

// dropFloor is called when a message was lost unchecked while this member
// abstains. A round of view reports begun before that gives no floor any more. A
// floor given by the operator no longer counts if own: the message names this member's
// key. The floor dropped stays a least
// value of the next one, in the record too, and what was shown stays covered. It
// reports whether this costs a round: a second loss before the next round begins
// does not. After an own message a floor from the operator does not count from here on,
// also if there was no floor yet.
func (e *ConsensusEngine) dropFloor(own bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.floorGiven && !own && e.collectedFloor == 0 && !e.roundBegun {
		return false
	}
	if e.silentLocked() && e.ownHeard != nil && e.ownHeard.Early && (own || !e.floorGiven) {
		note := *e.ownHeard
		note.Seq, note.Early = note.Seq+1, false
		e.ownHeard, e.leastUnwritten = &note, true
		e.writeLeastFloorLocked()
	}
	if !e.silentLocked() || !e.roundBegun && !e.hasFloorLocked() {
		return false
	}
	if e.floorGiven && own {
		e.floorGiven, e.floorBarred, e.leastUnwritten = false, true, true
	}
	if e.ownHeard != nil && e.ownHeard.Counts {
		note := *e.ownHeard
		note.Seq, note.Counts = note.Seq+1, false
		e.ownHeard, e.leastUnwritten = &note, true
	}
	e.writeLeastFloorLocked()
	e.leastFloor = max(e.leastFloor, e.collectedFloor)
	e.collectedFloor, e.roundBegun = 0, false
	e.reportsFrom++
	return true
}

// beginReportRound is called before a round of view reports draws its nonce; from
// goes with the floor it gives. needed is false when a floor is collected already, the
// member waits for a commit above an own message (own_heard.go), or it does not abstain.
func (e *ConsensusEngine) beginReportRound() (from uint64, needed bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.floorPending || e.collectedFloor != 0 || e.heardFloorLocked() {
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
// caller verified (own_heard.go).
func (e *ConsensusEngine) noteOwnSigned(msg *ConsensusMsg) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m, ok := ownSignedOf(msg); ok {
		e.takeOwnLocked(m)
	}
}

// noteOwnMessageLocked is noteOwnSigned for a message that nobody has checked yet.
// Caller must hold e.mu.
func (e *ConsensusEngine) noteOwnMessageLocked(msg *ConsensusMsg) {
	if i, ok := messageSenderIndex(msg); !ok || i != e.myIndex || !e.ownNeedsCheckLocked(msg) || e.verifySender(msg) != nil {
		return
	}
	if m, ok := ownSignedOf(msg); ok {
		e.takeOwnLocked(m)
	}
}

// writeLeastFloorLocked puts the view of an own message, or the loss that bars a given
// floor, into the record. After a failure the next own message, the next mark or the
// timer tries again. Caller must hold e.mu.
func (e *ConsensusEngine) writeLeastFloorLocked() {
	if !e.leastUnwritten || e.voteJournal == nil || !e.silentLocked() || e.restoreHalt != nil {
		return
	}
	st := e.snapshotState()
	st.chaindataFirst = e.ownHeard != nil
	if err := e.writeRecord(st); err != nil {
		log.Error("hotstuff: the least vote floor is not in the record yet", "floor", e.leastFloor, "givenFloorBarred", e.floorBarred, "err", err)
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

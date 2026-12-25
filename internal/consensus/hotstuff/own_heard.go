// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A message with this member's own signature that this member did not sign.
//
// A proposal, a vote, a commit vote and a Timeout are in the record before they leave,
// and so is the entry into the view of a NewView. So a verified own message of these in a
// view above the highest view of any kind in the record, and above every floor, was signed
// somewhere else. A view report is in no record: it shows nothing. After such a message the
// member signs nothing until it holds a commit above that view, as after a lost record
// (abstain.go), whether it was signing or abstaining. If it was signing, the commit must
// also be a new one, above the view that the member is in (waitAgainLocked). That is on disk, beside the record
// and in the same transaction, before anything else is done; until the write succeeds the
// member signs nothing either. The view takes the place of a floor that the operator gave.
//
// If it happens again after the member came back (ownHeard.First), or if an own proposal, vote or
// commit vote names another block than the record does for the same view and kind,
// the member halts with the durable halt file (safety_halt_file.go). When the file of a
// second signer is gone, the member waits for a new commit above every view heard. A double
// signature halts it again at every start.
//
// The record holds the last view and block of the Round-1 votes (an own proposal is
// one), of the commit votes and of the released block, and the highest view of the
// Timeouts. So an older own vote shows nothing: a line in the log, at a bounded rate.
// A Timeout may be sent again with a higher certificate, and of a NewView the record has
// the view only; of these only a view above the record counts.

package hotstuff

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// ownHeardKey is the note's key beside the consensus record. The record of an older
// version does not have it, and that version leaves it alone.
var ownHeardKey = []byte("own_heard_v1")

const signedElsewhere = "this key has signed elsewhere; look for a second process or a copied directory"

// oldOwnInterval is the least time between two lines about old own messages.
const oldOwnInterval = time.Minute

// The states of ownHeard.Halt.
const (
	ownHaltNone    = iota
	ownHaltOrdered // the halt file may not be there yet: a start writes it
	ownHaltFiled   // the file was written
	ownHaltLifted  // a start found no file any more: a new commit is needed
)

// ownHeard is the durable note of an own message that this member did not sign. A
// value is never changed after it was put into a snapshot.
type ownHeard struct {
	Seq     uint64 // the higher one is the later one
	Kind    string
	View    ViewNumber
	Block   types.Hash
	Message []byte // as signed

	// Above is the view that a commit must be above. Counts: it is a floor by itself,
	// since the member had a record or a given floor before.
	Above  ViewNumber
	Counts bool
	// First: the next own message after the return halts. The member had a record, or a
	// floor from its operator, which says that nothing above it is signed. Above a floor
	// from view reports it can be a message from before the loss.
	First bool
	// Early: heard before this member had any floor. A floor from the operator counts
	// until a message is lost, as at a lost record without a note.
	Early bool `json:",omitempty"`

	// Halt is not ownHaltNone when it was the second time, or Recorded, the block that
	// the record has for View, is another one.
	Halt     uint8
	Recorded *types.Hash `json:",omitempty"`
	// Earlier is the first message, if Message is not.
	Earlier *ownHeard `json:",omitempty"`
}

// double reports whether the note shows two blocks signed for one view.
func (o *ownHeard) double() bool { return o.Recorded != nil }

func (o *ownHeard) String() string {
	s := fmt.Sprintf("own %s heard: view %d block %s, message %x\nhighest own view heard: %d", o.Kind, o.View, o.Block.Hex(), o.Message, o.Above)
	if o.Recorded != nil {
		s += fmt.Sprintf("\nown %s in the record: view %d block %s", o.Kind, o.View, o.Recorded.Hex())
	}
	if o.Earlier != nil {
		s += "\nearlier: " + o.Earlier.String()
	}
	return s
}

// loadOwnHeard reads the note, nil for none.
func loadOwnHeard(tx kv.Tx) (*ownHeard, error) {
	raw, err := tx.GetOne(modules.HotStuffState, ownHeardKey)
	if err != nil || raw == nil {
		return nil, err
	}
	o := new(ownHeard)
	if err := json.Unmarshal(raw, o); err != nil {
		return nil, fmt.Errorf("the note of an own message signed elsewhere is not readable: %w", err)
	}
	return o, nil
}

// saveOwnHeard writes the note unless the stored one is as late: a snapshot can be old.
func saveOwnHeard(tx kv.RwTx, o *ownHeard) error {
	if o == nil {
		return nil
	}
	if old, err := loadOwnHeard(tx); err != nil || old != nil && old.Seq >= o.Seq {
		return err
	}
	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return tx.Put(modules.HotStuffState, ownHeardKey, raw)
}

// ownSigned is a message with the signature of this member's key.
type ownSigned struct {
	kind    string
	view    ViewNumber
	block   types.Hash
	message func() []byte
	// byBlock: the record keeps the block for this kind.
	byBlock bool
}

const (
	ownVoteKind       = "vote"
	ownCommitVoteKind = "commit vote"
	ownProposalKind   = "proposal"
	ownTimeoutKind    = "Timeout"
	ownNewViewKind    = "NewView"
)

func ownSignedOf(msg *ConsensusMsg) (m ownSigned, ok bool) {
	m = ownSigned{view: messageView(*msg), byBlock: true, message: func() []byte {
		raw, err := EncodeConsensusMsg(msg)
		if err != nil {
			return nil
		}
		return raw
	}}
	if m.view == 0 {
		return m, false
	}
	switch p := msg.Payload.(type) {
	case *Vote:
		m.kind, m.block = ownVoteKind, p.BlockHash
	case *CommitVote:
		m.kind, m.block = ownCommitVoteKind, p.BlockHash
	case *Proposal:
		m.kind, m.block = ownProposalKind, p.BlockHash
	case *TimeoutMessage:
		m.kind, m.byBlock = ownTimeoutKind, false
	case *NewViewMsg:
		m.kind, m.byBlock = ownNewViewKind, false
	default:
		return m, false
	}
	return m, true
}

type ownVerdict uint8

const (
	ownKnown     ownVerdict = iota // an echo, or it shows nothing
	ownOld                         // the record no longer reaches back to it
	ownElsewhere                   // above all that this member signed
	ownDouble                      // another block than the record's
)

// judgeOwnLocked compares an own message with the record; recorded is the block the
// record has for the view and kind, nil for none. It checks no signature. Caller must
// hold e.mu.
func (e *ConsensusEngine) judgeOwnLocked(m ownSigned) (v ownVerdict, recorded *types.Hash) {
	voted, votedHash, commit, commitHash := e.roundState.VoteCommitments()
	switch {
	case m.kind == ownCommitVoteKind && m.view == commit:
		recorded = &commitHash
	case (m.kind == ownVoteKind || m.kind == ownProposalKind) && m.view == voted:
		recorded = &votedHash
	case m.kind == ownProposalKind && m.view == e.sealReservedView:
		reserved := e.sealReservedHash
		recorded = &reserved
	}
	if recorded != nil {
		if *recorded != m.block {
			return ownDouble, recorded
		}
		return ownKnown, recorded
	}
	top := max(voted, commit, e.roundState.HighestTimeoutView(), e.sealReservedView,
		e.voteFloor, e.leastFloor, e.collectedFloor)
	if m.kind == ownNewViewKind {
		// The record has the entry into its view instead.
		top = max(top, e.roundState.CurrentView(), e.journalledEntryView, e.restoredView)
	}
	switch {
	case m.view > top:
		return ownElsewhere, nil
	case m.byBlock && (e.ownHeard == nil || e.ownHeard.View != m.view):
		return ownOld, nil
	}
	return ownKnown, nil
}

// ownNeedsCheck reports whether a message that names this member as its sender is
// worth the check of its signature. An abstaining member checks each of them.
func (e *ConsensusEngine) ownNeedsCheck(msg *ConsensusMsg) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ownNeedsCheckLocked(msg)
}

func (e *ConsensusEngine) ownNeedsCheckLocked(msg *ConsensusMsg) bool {
	m, ok := ownSignedOf(msg)
	if !ok || !e.profile1() || !e.isMember() {
		return false
	}
	if e.silentLocked() {
		return true
	}
	v, _ := e.judgeOwnLocked(m)
	return v > ownOld || v == ownOld && time.Since(e.oldOwnLogged) >= oldOwnInterval
}

// takeOwnLocked acts on an own message whose signature was verified. Caller must hold
// e.mu.
func (e *ConsensusEngine) takeOwnLocked(m ownSigned) {
	if !e.profile1() || !e.isMember() {
		return
	}
	silent := e.silentLocked()
	verdict, recorded := e.judgeOwnLocked(m)
	if silent {
		e.shownFloor = max(e.shownFloor, m.view)
	}
	switch {
	case verdict == ownDouble:
		e.hearLocked(m, recorded)
		return
	case verdict == ownOld && time.Since(e.oldOwnLogged) >= oldOwnInterval:
		e.oldOwnLogged = time.Now()
		log.Warn("hotstuff: an own message of a view that the record does not reach back to; nothing follows from it", "kind", m.kind, "view", m.view, "block", m.block)
	case verdict == ownElsewhere:
		e.hearLocked(m, nil)
		return
	}
	e.writeLeastFloorLocked()
}

// hearLocked makes this member wait for a commit above the view of m, or halt if it is
// the second time or recorded, the block of the record, is another one. While the member
// waits, a message only raises the view, unless there is such a block. Nothing is
// signed from here on, also while the record cannot be written. The note is of a fixed
// size: the first message, the one that led to the halt, and the highest view of all.
// Caller must hold e.mu.
func (e *ConsensusEngine) hearLocked(m ownSigned, recorded *types.Hash) {
	old, silent := e.ownHeard, e.silentLocked()
	halts := recorded != nil || old != nil && old.First && !silent
	keep := old != nil && (old.double() || !halts && silent)
	if keep && silent && m.view <= old.Above {
		e.writeLeastFloorLocked()
		return
	}
	counts := !silent || e.floorGiven || e.heardFloorLocked()
	// A lost record without a floor yet: the key may have signed anything.
	early := silent && !e.hasFloorLocked() && !e.floorBarred && (old == nil || old.Early)
	first := !silent || e.floorGiven || e.floorBarred || old != nil && old.First
	if !silent {
		e.waitAgainLocked()
	} else if counts {
		e.reportsFrom++ // no round of view reports under way raises the floor any more
		e.floorGiven, e.floorBarred = false, e.floorBarred || e.floorGiven
	}
	e.leastFloor = max(e.leastFloor, m.view)
	e.shownFloor = max(e.shownFloor, m.view)
	var note ownHeard
	if keep {
		note = *old
	} else {
		note = ownHeard{Kind: m.kind, View: m.view, Block: m.block, Message: slices.Clone(m.message()), Recorded: recorded}
		if old != nil {
			note.Seq = old.Seq
		}
		if old != nil && old.First {
			earlier := *old
			if old.Earlier != nil {
				earlier = *old.Earlier
			}
			note.Earlier = &earlier
		}
	}
	note.Seq, note.Above, note.Counts, note.First, note.Early = note.Seq+1, e.leastFloor, counts, first, early
	if halts {
		note.Halt = ownHaltOrdered
	}
	e.ownHeard, e.leastUnwritten = &note, true
	e.writeLeastFloorLocked()
	switch {
	case recorded != nil:
		log.Error("hotstuff: "+signedElsewhere+". Two blocks are signed in one view; this member halts",
			"view", m.view, "kind", m.kind, "block", m.block, "recordedBlock", *recorded, "onDisk", !e.leastUnwritten)
	case halts:
		log.Error("hotstuff: "+signedElsewhere+". It is not the first time; this member halts",
			"view", m.view, "kind", m.kind, "block", m.block, "onDisk", !e.leastUnwritten)
	case early:
		if time.Since(e.ownRaisedLogged) < oldOwnInterval {
			break
		}
		e.ownRaisedLogged = time.Now()
		log.Warn("hotstuff: an own message from before this record; the abstention ends with a commit above it", "view", m.view, "kind", m.kind, "onDisk", !e.leastUnwritten)
	case silent && old != nil:
		if time.Since(e.ownRaisedLogged) < oldOwnInterval {
			break
		}
		e.ownRaisedLogged = time.Now()
		log.Error("hotstuff: one more own message above the one before; the member waits for a commit above it", "view", m.view, "kind", m.kind, "block", m.block, "onDisk", !e.leastUnwritten)
	case !first:
		log.Warn("hotstuff: an own message above the floor from view reports, from before this record or signed elsewhere; the abstention ends with a commit above it",
			"view", m.view, "kind", m.kind, "block", m.block, "commitAbove", e.leastFloor, "onDisk", !e.leastUnwritten)
	default:
		log.Error("hotstuff: "+signedElsewhere+". This member signs nothing until it holds a commit above that view",
			"view", m.view, "kind", m.kind, "block", m.block, "commitAbove", e.leastFloor, "onDisk", !e.leastUnwritten)
	}
	if halts {
		e.haltOnOwnLocked()
	}
}

// waitAgainLocked puts a signing member back into the abstention, in memory. The commit
// that ends it must be above all that the member signed, the view it is in, and every
// commit it holds now, also one whose block has no place yet: the own message can be of an
// earlier view than these. The caller writes leastFloor, so it holds over a restart. Caller
// must hold e.mu.
func (e *ConsensusEngine) waitAgainLocked() {
	voted, _, commit, _ := e.roundState.VoteCommitments()
	e.leastFloor = max(e.leastFloor, e.collectedFloor, e.voteFloor, voted, commit, e.roundState.HighestTimeoutView(), e.sealReservedView,
		e.roundState.CurrentView(), e.journalledEntryView, e.restoredView,
		e.roundState.LastCommittedQC().View, e.persistedCommitted.View, e.ch.heard.View, e.roundState.LockedQC().View)
	e.shownFloor = max(e.shownFloor, e.leastFloor)
	e.voteFloor, e.collectedFloor, e.floorPending = 0, 0, true
	e.floorGiven, e.floorBarred, e.floorZero, e.floorLocked = false, false, false, false
	e.abstentionCommits, e.endAsked, e.roundBegun = nil, false, false
	e.reportsFrom++
	if e.waitsAgain != nil {
		e.waitsAgain()
	}
}

// ownHeardAbove is the highest view that the note asks a commit to be above, 0 for no
// note. waits is false while a floor from the operator counts beside it (ownHeard.Early).
func (e *ConsensusEngine) ownHeardAbove() (view ViewNumber, waits bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ownHeardAboveLocked()
}

// ownHeardAboveLocked is ownHeardAbove. Caller must hold e.mu.
func (e *ConsensusEngine) ownHeardAboveLocked() (view ViewNumber, waits bool) {
	if e.ownHeard == nil {
		return 0, false
	}
	return e.ownHeard.Above, !e.ownHeard.Early
}

// heardFloorLocked reports whether the view of the note is a floor that a commit can
// be above. Caller must hold e.mu.
func (e *ConsensusEngine) heardFloorLocked() bool {
	return e.ownHeard != nil && e.ownHeard.Counts && e.ownHeard.Above >= e.leastFloor
}

// haltOnOwnLocked halts the service for the note and writes down that the file is
// there. Caller must hold e.mu.
func (e *ConsensusEngine) haltOnOwnLocked() {
	if e.ownHalt == nil || !e.ownHalt(e.ownHeard) {
		return
	}
	note := *e.ownHeard
	note.Seq, note.Halt = note.Seq+1, ownHaltFiled
	e.ownHeard, e.leastUnwritten = &note, true
	e.writeLeastFloorLocked()
}

// restoreOwnHeard takes up the note, and the view of the record. Must only be called
// before the engine starts processing events.
func (e *ConsensusEngine) restoreOwnHeard(note *ownHeard, view ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ownHeard, e.restoredView = note, view
	if note != nil && note.Halt >= ownHaltFiled {
		e.heldView = math.MaxUint64 // none counts before waitAfterOwnHalt
	}
}

// setOwnHalt gives the engine the service's halt for a second signer, which reports
// whether it is on disk, and what the service does when a signing member waits again.
// Both are called with e.mu held. The halt for a double signature, and one that a run
// before ordered and may not have written, are carried out now. Must only be called
// before the engine starts processing events, after the vote journal is set.
func (e *ConsensusEngine) setOwnHalt(halt func(*ownHeard) (onDisk bool), waitsAgain func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ownHalt, e.waitsAgain = halt, waitsAgain
	if e.ownHeard == nil || e.ownHeard.Halt != ownHaltOrdered && !e.ownHeard.double() {
		return
	}
	e.keepsWaitingLocked(e.ownHeard.Above, e.ownHeard.Halt)
	log.Error("hotstuff: "+signedElsewhere+". This member signs nothing", "evidence", e.ownHeard.String())
	e.haltOnOwnLocked()
}

// keepsWaitingLocked makes the note ask for a commit above view at least, and writes it.
// Caller must hold e.mu.
func (e *ConsensusEngine) keepsWaitingLocked(view ViewNumber, halt uint8) {
	note := *e.ownHeard
	if !e.silentLocked() {
		e.waitAgainLocked()
		note.Counts, note.First = true, true
	}
	e.leastFloor = max(e.leastFloor, view)
	note.Seq, note.Above, note.Halt = note.Seq+1, e.leastFloor, halt
	e.ownHeard, e.leastUnwritten = &note, true
	e.writeLeastFloorLocked()
}

// waitAfterOwnHalt makes a member that was halted for a second signer, and is not any more,
// wait for a commit that arrives after this start. Its view must be above every own message
// heard, as before; one that the member holds already does not end the wait. Must only be
// called before the engine starts processing events, after the stored commits were taken.
func (e *ConsensusEngine) waitAfterOwnHalt() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.heldView == 0 || e.forkedOrHaltedLocked() {
		return
	}
	if e.ownHeard.Halt == ownHaltFiled {
		e.keepsWaitingLocked(e.ownHeard.Above, ownHaltLifted)
	}
	e.heldView = max(e.roundState.LastCommittedQC().View, e.persistedCommitted.View)
	if lock := e.roundState.LockedQC(); lock.View > e.heldView && e.adoptedCommitQC(lock) {
		e.heldView = lock.View
	}
	if e.silentLocked() {
		log.Warn("hotstuff: no longer halted for a second signer; this member signs nothing until it gets a new commit",
			"commitAbove", e.leastFloor, "heldCommitView", e.heldView, "onDisk", !e.leastUnwritten)
	}
}

// ownNotePrefix starts the line of the halt file that has the whole note, after a checksum.
// If the note did not get into the database, the next start takes it from there.
const ownNotePrefix = "note: "

func ownNoteLine(o *ownHeard) (string, error) {
	raw, err := json.Marshal(o)
	return ownNotePrefix + ownNoteSum(raw) + " " + string(raw), err
}

func ownNoteSum(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// haltOnOwnMessage is the halt of setOwnHalt: at once in memory, then on disk.
func (s *Service) haltOnOwnMessage(dataDir string) func(*ownHeard) bool {
	return func(o *ownHeard) bool {
		s.safetyHalted.Store(true)
		metricSafetyHalted.Set(1)
		meaning := secondSignerMeaning
		if o.double() {
			meaning = doubleSignatureMeaning
		}
		evidence := signedElsewhere + "\n" + o.String()
		if line, err := ownNoteLine(o); err == nil {
			evidence += "\n" + line
		}
		return s.recordHalt(kindHalt{dataDir, evidence, meaning})
	}
}

// ownHeardInHaltFile returns the latest note in the halt file, nil for none. The error
// says that one there is damaged.
func ownHeardInHaltFile(dataDir string) (o *ownHeard, err error) {
	if dataDir == "" {
		return nil, nil
	}
	body, rerr := os.ReadFile(SafetyHaltFilePath(dataDir))
	if rerr != nil {
		return nil, nil // no file, or restoreSafetyHalt has said so
	}
	for _, line := range strings.Split(string(body), "\n") {
		rest, ok := strings.CutPrefix(line, ownNotePrefix)
		if !ok {
			continue
		}
		sum, raw, _ := strings.Cut(rest, " ")
		found := new(ownHeard)
		if sum != ownNoteSum([]byte(raw)) || json.Unmarshal([]byte(raw), found) != nil {
			err = errors.New("its line is damaged or cut off")
		} else if o == nil || found.Seq > o.Seq {
			o = found
		}
	}
	return o, err
}

// takeFiledNote takes up the note of the halt file if it is later than that of the
// database and shows what it says: this member's own messages, and for a double
// signature the other block in the record. Must only be called before the engine starts
// processing events, after the record was restored.
func (e *ConsensusEngine) takeFiledNote(note *ownHeard) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ownHeard != nil && e.ownHeard.Seq >= note.Seq {
		return nil
	}
	for o := note; o != nil; o = o.Earlier {
		msg, err := DecodeConsensusMsg(o.Message)
		if err != nil {
			return err
		}
		if o.inCert() {
			if err := e.verifyOwnCertNote(o, msg); err != nil {
				return err
			}
			continue
		}
		m, ok := ownSignedOf(msg)
		if from, named := messageSenderIndex(msg); !ok || !named || from != e.myIndex || m.kind != o.Kind || m.view != o.View || m.block != o.Block {
			return errors.New("it is not of the message beside it, or that is not this member's")
		}
		if err := e.verifySender(msg); err != nil {
			return err
		}
		if o.Recorded == nil {
			continue
		}
		if verdict, recorded := e.judgeOwnLocked(m); verdict != ownDouble || *recorded != *o.Recorded {
			return errors.New("the record does not have the other block that it names")
		}
	}
	taken := *note
	taken.Halt = ownHaltOrdered // the file is there, so it was
	e.ownHeard = &taken
	return nil
}

// watchOwnMessages installs what an own message signed elsewhere leads to.
func (s *Service) watchOwnMessages(ce *ConsensusEngine) {
	note, err := ownHeardInHaltFile(s.engine.DataDir())
	if note != nil {
		err = errors.Join(err, ce.takeFiledNote(note))
	}
	if err != nil {
		log.Error("hotstuff: a note of an own message in the halt file cannot be used, nothing of it is written to the database. The file halts this member all the same: leave it where it is",
			"file", SafetyHaltFilePath(s.engine.DataDir()), "err", err)
	}
	ce.setOwnHalt(s.haltOnOwnMessage(s.engine.DataDir()), s.arrived.resume)
}

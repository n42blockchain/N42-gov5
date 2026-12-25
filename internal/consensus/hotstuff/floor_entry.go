// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Floor entry (prototype, default off). A validator started with an
// operator vote floor F far above its view signs only Timeouts below F and
// climbs by timeout certificates: at most one tenure window per TC, one
// view per TC at an epoch boundary, with the pacemaker backed off to its
// maximum. Two switchable remedies, selected by --consensus.floor-entry:
//
//   - direct: at start, the engine enters E = FloorEntryView(F) at once,
//     without a QC, TC or JC for E. It signs nothing in any view below E
//     (it is never in one again) and only times out at E. With a quorum
//     sharing F, one TC at E forms after one base timeout and VAT(E) gets
//     an ordinary proposal justified by that TC.
//   - fixed-base: no jump; while the current view is below the vote floor
//     the view timer uses the base timeout with no back-off (c = 0).
//
// Design note: docs/design/vote-floor-entry.md.

package hotstuff

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/log"
)

// FloorEntryMode selects how a node whose operator vote floor is above its
// view reaches the floor.
type FloorEntryMode uint8

const (
	// FloorEntryOff is the current behaviour: walk up by TCs with the
	// ordinary back-off.
	FloorEntryOff FloorEntryMode = iota
	// FloorEntryDirect enters FloorEntryView(F) at start.
	FloorEntryDirect
	// FloorEntryFixedBase keeps walking by TCs, but the view timer uses the
	// base timeout without back-off while the view is below the floor.
	FloorEntryFixedBase
)

// String names the mode as the flag spells it.
func (m FloorEntryMode) String() string {
	switch m {
	case FloorEntryOff:
		return "off"
	case FloorEntryDirect:
		return "direct"
	case FloorEntryFixedBase:
		return "fixed-base"
	}
	return fmt.Sprintf("FloorEntryMode(%d)", uint8(m))
}

// ParseFloorEntryMode parses the --consensus.floor-entry value ("" is off).
func ParseFloorEntryMode(s string) (FloorEntryMode, error) {
	switch s {
	case "", "off":
		return FloorEntryOff, nil
	case "direct":
		return FloorEntryDirect, nil
	case "fixed-base":
		return FloorEntryFixedBase, nil
	}
	return FloorEntryOff, fmt.Errorf("consensus.floor-entry %q: want off, direct or fixed-base", s)
}

// ErrFloorEntryEpoch refuses a direct floor entry whose target view lies in
// an epoch whose validator set this node does not know exactly: a set
// change is staged, or the entry would cross an epoch boundary of a
// non-fixed set (a carried-forward set is not exact, AM50-1c (i)).
var ErrFloorEntryEpoch = errors.New("floor entry refused: the validator set at the entry view is not known exactly")

// FloorEntryView is E for a floor f: the smallest view >= f that a timeout
// certificate can enter under the rule, i.e. some VAT(x) with x < E. With
// rotation on (tenure t > 1) those are the tenure-window starts (multiples
// of t) and the epoch boundaries b = k*L + 1 (k >= 1), where the
// ViewAfterTimeout clamp lands; without rotation, or at tenure 1, every
// view is one (VAT(x) = x + 1) and E = f. A floor chosen as a multiple of
// the tenure gives E = f. Zero stays zero (no floor).
func (r EnterRule) FloorEntryView(f ViewNumber) ViewNumber {
	if f <= 1 {
		return f
	}
	rotate := r.Rotate && f-1 >= r.RotateFrom
	if !rotate || r.Tenure <= 1 {
		return f
	}
	e := f
	if rem := f % r.Tenure; rem != 0 {
		w := f - rem + r.Tenure
		if w < f { // overflow: stay at f
			return f
		}
		e = w
	}
	if r.EpochLength > 0 {
		k := (f - 1 + r.EpochLength - 1) / r.EpochLength // ceil((f-1)/L), f-1 >= 1
		if b := k*r.EpochLength + 1; b >= f && b < e {
			e = b
		}
	}
	return e
}

// SetFloorEntryMode selects the floor-entry mode. Call before Start.
func (e *ConsensusEngine) SetFloorEntryMode(m FloorEntryMode) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.floorEntryMode = m
}

// FloorEntryMode returns the selected floor-entry mode.
func (e *ConsensusEngine) FloorEntryMode() FloorEntryMode {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.floorEntryMode
}

// timerTimeouts is the consecutive-timeout count the view timer of view
// uses: c, or 0 under FloorEntryFixedBase while view is at or below
// E = FloorEntryView(F), F the operator floor of this start. E is the last
// walk view: the first TC-enterable view >= F, where the node can still
// only time out (E = F when F is a tenure multiple). A journalled or
// view-report floor never switches the back-off off. Only the timer
// duration changes; c itself (journalled, AM33) is kept. Caller must hold
// e.mu.
func (e *ConsensusEngine) timerTimeouts(view ViewNumber) uint32 {
	if e.floorEntryMode == FloorEntryFixedBase && e.operatorFloor > 0 &&
		view <= e.enterRuleLocked().FloorEntryView(e.operatorFloor) {
		return 0
	}
	return e.roundState.ConsecutiveTimeouts()
}

// FloorEntryMinGap is the smallest distance E - view a direct floor entry
// accepts: one epoch of the chain-94 schedule (200 views). An R5 rebuild
// sets its floor about 20 views above the network (and the TC walk there
// takes seconds); the cutover gap is about 2,767. A floor closer than this
// is refused, so a "direct" left in a unit file or a config never turns a
// single-member rebuild into a jump that gives up the Timeouts a quorum
// with one member down needs (mxb3 Q4).
const FloorEntryMinGap ViewNumber = 200

// Refusals of a direct floor entry. Each fails the start: the operator
// either removes --consensus.floor-entry or fixes F.
var (
	// ErrFloorEntryStarted: the engine already handled an event.
	ErrFloorEntryStarted = errors.New("floor entry refused: the engine has started")
	// ErrFloorEntryRepeat: the journal already holds a floor >= F (one-shot).
	ErrFloorEntryRepeat = errors.New("floor entry refused: the journal already holds a floor at or above the operator floor (one-shot)")
	// ErrFloorEntryGap: 0 < E - view < FloorEntryMinGap (not a cutover gap).
	ErrFloorEntryGap = errors.New("floor entry refused: the entry view is less than FloorEntryMinGap views above the current view")
	// ErrFloorEntryPast: the member is already at or past E.
	ErrFloorEntryPast = errors.New("floor entry refused: the member is already at or past the entry view")
	// ErrFloorEntryNoJournal: a start without a consensus record that is
	// not a CP1 snapshot start (genesis sync, a wiped or foreign datadir).
	// Cutover preparation members start from a copy of the source datadir,
	// which carries the record.
	ErrFloorEntryNoJournal = errors.New("floor entry refused: no consensus record and not a CP1 snapshot start")
	// ErrFloorEntryAbstaining: the member waits for a commit above the
	// operator floor, and it has to follow the others to see one.
	ErrFloorEntryAbstaining = errors.New("floor entry refused: the member abstains until a commit above the operator floor")
)

// EnterOperatorFloor is the direct floor entry (FloorEntryDirect), for
// cutover preparation only. With F the operator floor of this start
// (SetOperatorVoteFloor, the only source: a journalled floor, a
// view-report floor or anything a peer sent never enters) and
// E = FloorEntryView(F), it refuses, failing the start:
//
//   - ErrFloorEntryStarted once the engine handled any event, timer
//     expiry, announce, view report, view certificate or seal reservation
//     (it runs at recovery, before Service.Start installs the vote journal
//     and starts any of them);
//   - ErrFloorEntryRepeat when the journal holds a floor >= F (one-shot);
//   - ErrFloorEntryPast when the member is already at or past E;
//   - ErrFloorEntryGap when E - view < FloorEntryMinGap;
//   - ErrFloorEntryEpoch unless the validator set at E is the current set
//     exactly: a fixed set (profile 1) or epochs disabled, or E in the
//     current epoch with no set change staged.
//
// Otherwise it raises the vote floor to E (E >= F: no vote, CommitVote or
// proposal at E either, the node only times out there), resets c (the
// first timer at E is the base timeout, as after a restart) and advances
// to E (epochs of a fixed set carried forward, the view timer armed).
//
// Ordering: at recovery the engine has no journal yet, so the view moves
// in memory first and Service.applyFloorEntry then writes the record (view
// E, floor E) to the main store; Start copies it to a separate vote store
// (seedVoteStore) and only then installs the journal and starts the event
// loop. Nothing can be signed in between, which is what
// ErrFloorEntryStarted enforces. When a journal is installed (tests), the
// entry is journalled before the view moves.
//
// Callers must refuse a start without a consensus record that is not a
// CP1 snapshot start before calling it (ErrFloorEntryNoJournal): the
// engine cannot tell a fresh record from a recovered one.
// Service.applyFloorEntry, the only caller, does.
//
// No certificate is formed or kept. The lock, the committed QC, the vote
// record and the entry certificates are left as they are. It returns the
// views before and after; from == to when nothing was entered (the mode is
// not direct, or no operator floor was given).
func (e *ConsensusEngine) EnterOperatorFloor() (from, to ViewNumber, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	from = e.roundState.CurrentView()
	if e.floorEntryMode != FloorEntryDirect || e.operatorFloor == 0 || e.floorPending {
		return from, from, nil
	}
	refuse := func(base error, msg string, ctx ...interface{}) (ViewNumber, ViewNumber, error) {
		log.Error("hotstuff: floor entry refused: "+msg, append([]interface{}{"view", from, "F", e.operatorFloor}, ctx...)...)
		return from, from, fmt.Errorf("%w (view %d, F %d)", base, from, e.operatorFloor)
	}
	if e.eventsStarted {
		return refuse(ErrFloorEntryStarted, "the engine has started")
	}
	if e.journalFloor >= e.operatorFloor {
		return refuse(ErrFloorEntryRepeat, "one-shot, the journal already holds a floor >= F", "journalFloor", e.journalFloor)
	}
	target := e.enterRuleLocked().FloorEntryView(e.operatorFloor)
	if target <= from {
		return refuse(ErrFloorEntryPast, "the member is already at or past E, remove the flag", "E", target)
	}
	if !certViewValid(target) || target-from < FloorEntryMinGap {
		return refuse(ErrFloorEntryGap, "not a cutover gap", "E", target, "minGap", FloorEntryMinGap)
	}
	if em := e.epochManager; em != nil && em.EpochsEnabled() && !em.FixedSet() {
		if em.HasStagedNext() || em.EpochForView(uint64(target)) != em.CurrentEpoch() {
			staged, _, _, _ := em.StagedEpochInfo()
			log.Error("hotstuff: floor entry refused, the validator set at the entry view is not known exactly",
				"view", from, "floor", e.operatorFloor, "entryView", target,
				"currentEpoch", em.CurrentEpoch(), "entryEpoch", em.EpochForView(uint64(target)),
				"staged", em.HasStagedNext(), "stagedEpoch", staged)
			return from, from, fmt.Errorf("%w: view %d (epoch %d), entry view %d (epoch %d), set change staged %v",
				ErrFloorEntryEpoch, from, em.CurrentEpoch(), target, em.EpochForView(uint64(target)), em.HasStagedNext())
		}
	}
	prevFloor, prevC := e.voteFloor, e.roundState.ConsecutiveTimeouts()
	e.voteFloor = max(e.voteFloor, target)
	e.roundState.ResetConsecutiveTimeouts()
	if e.voteJournal != nil && e.isMember() && e.journalledEntryView < target {
		st := e.snapshotState()
		st.View = target
		if err := e.writeRecord(st); err != nil {
			e.voteFloor = prevFloor
			e.roundState.SetConsecutiveTimeouts(prevC)
			return from, from, fmt.Errorf("floor entry to view %d not journalled: %w", target, err)
		}
		e.journalledEntryView = target
	}
	if err := e.advanceToView(target); err != nil {
		return from, e.roundState.CurrentView(), err
	}
	to = e.roundState.CurrentView()
	logFloorEntry(e.floorEntryMode, e.operatorFloor, to, from, e.roundState.LockedQC().View,
		e.roundState.LastCommittedQC().View)
	return from, to, nil
}

// logFloorEntry writes the one WARN line of a floor entry, naming F, E and
// the mode (cutover preparation only; docs/design/vote-floor-entry-runbook.md).
// A variable so tests can count it.
var logFloorEntry = func(mode FloorEntryMode, floor, entry, from, lockView, committedView ViewNumber) {
	log.Warn("hotstuff: floor entry: entered the operator vote floor without a certificate (cutover preparation only)",
		"mode", mode.String(), "F", floor, "E", entry, "fromView", from,
		"lockedQCView", lockView, "committedQCView", committedView)
}

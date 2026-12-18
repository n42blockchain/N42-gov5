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
// uses: c, or 0 under FloorEntryFixedBase while view is below the vote
// floor. Only the timer duration changes; c itself (journalled, AM33) is
// kept. Caller must hold e.mu.
func (e *ConsensusEngine) timerTimeouts(view ViewNumber) uint32 {
	if e.floorEntryMode == FloorEntryFixedBase && view < e.voteFloor {
		return 0
	}
	return e.roundState.ConsecutiveTimeouts()
}

// EnterOperatorFloor is the direct floor entry (FloorEntryDirect). With F
// the operator floor (SetOperatorVoteFloor, the only source: a journalled
// floor, a view-report floor or anything a peer sent never enters) and
// E = FloorEntryView(F) above the current view, it:
//
//  1. refuses (ErrFloorEntryEpoch) unless the validator set at E is the
//     current set exactly: a fixed set (profile 1) or epochs disabled, or
//     E in the current epoch with no set change staged;
//  2. raises the vote floor to E (it was F; E >= F, so no vote, CommitVote
//     or proposal at E either -- the node only times out there);
//  3. resets c (the entry is a fresh start: the first timer at E is the
//     base timeout, as after a restart);
//  4. journals the entry (view E, floor E) when a journal is installed,
//     before anything moves, and returns the error otherwise;
//  5. advances to E (advanceToView: epochs of a fixed set carried forward,
//     the view timer armed).
//
// No certificate is formed or kept: E is entered without one. The lock,
// the committed QC, the vote record and the entry certificates are left
// as they are. It returns the views before and after; from == to when
// nothing was entered. Must only be called before the engine starts
// processing events (the service calls it at recovery).
func (e *ConsensusEngine) EnterOperatorFloor() (from, to ViewNumber, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	from = e.roundState.CurrentView()
	if e.floorEntryMode != FloorEntryDirect || e.operatorFloor == 0 || e.floorPending {
		return from, from, nil
	}
	target := e.enterRuleLocked().FloorEntryView(e.operatorFloor)
	if target <= from || !certViewValid(target) {
		return from, from, nil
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
		if err := e.voteJournal.JournalVote(st); err != nil {
			e.voteFloor = prevFloor
			e.roundState.consecutiveTimeouts = prevC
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

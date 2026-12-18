// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Floor entry (floor_entry.go): the entry-view rule, the epoch refusals,
// the operator-only source, the fixed-base timer and the record layout an
// older binary (the pin 3fc75ccb) reads.

package hotstuff

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

var feRule = EnterRule{Tenure: feTenure, EpochLength: feEpoch, Rotate: true}

// feLegit reports whether some TC enters v under rule: VAT(x) == v for an
// x < v (VAT(x) <= x + tenure, so x >= v - tenure).
func feLegit(rule EnterRule, v ViewNumber) bool {
	for x := v - min(v-1, ViewNumber(rule.Tenure)); x < v; x++ {
		if x >= 1 && rule.VAT(x) == v {
			return true
		}
	}
	return false
}

// E is the smallest TC-enterable view at or above F, for every F in a
// sweep covering several epochs, and F itself on the cutover numbers.
func TestFloorEntryViewRule(t *testing.T) {
	for f := ViewNumber(2); f < 5*feEpoch+50; f++ {
		e := feRule.FloorEntryView(f)
		if e < f || !feLegit(feRule, e) {
			t.Fatalf("F %d: E %d is not a TC-enterable view >= F", f, e)
		}
		for v := f; v < e; v++ {
			if feLegit(feRule, v) {
				t.Fatalf("F %d: E %d, but %d < E is enterable", f, e, v)
			}
		}
	}
	// Chain 94 cutover: F = 14,744,488 = 8 * 1,843,061; the next epoch
	// boundary is 14,744,601.
	const F = ViewNumber(14_744_488)
	if e := feRule.FloorEntryView(F); e != F {
		t.Fatalf("cutover F: E = %d, want F", e)
	}
	if vat := feRule.VAT(F); vat != F+8 {
		t.Fatalf("VAT(F) = %d, want F + 8", vat)
	}
	// A floor one past a window start lands on the next window start, or
	// on an epoch boundary before it.
	if e := feRule.FloorEntryView(401); e != 401 { // 401 = 2*200 + 1, a boundary
		t.Fatalf("E(401) = %d, want the boundary 401", e)
	}
	if e := feRule.FloorEntryView(402); e != 408 {
		t.Fatalf("E(402) = %d, want 408", e)
	}
	if e := feRule.FloorEntryView(395); e != 400 {
		t.Fatalf("E(395) = %d, want 400", e)
	}
	// No rotation, or tenure 1: every view is entered by a TC; E = F.
	for _, r := range []EnterRule{{Tenure: 8, EpochLength: 200}, {Tenure: 1, EpochLength: 200, Rotate: true}} {
		if e := r.FloorEntryView(403); e != 403 {
			t.Fatalf("rule %+v: E(403) = %d, want 403", r, e)
		}
	}
	if e := feRule.FloorEntryView(0); e != 0 {
		t.Fatalf("E(0) = %d", e)
	}
}

// feEngine is a member engine at view (lock genesis) with the given epoch
// manager and the floor-entry mode, with an operator floor when floor > 0.
func feEngine(t *testing.T, setup *testSetup, em *EpochManager, view, floor ViewNumber, mode FloorEntryMode, p1 bool) *ConsensusEngine {
	t.Helper()
	e := NewConsensusEngineWithEpochManager(0, setup.keys[0], em, 1000, 10000, make(chan EngineOutput, 1024))
	e.SetSelfAddress(setup.validators[0].Address)
	if p1 {
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(setup.vs)
	}
	e.mu.Lock()
	e.leaderTenure = feTenure
	e.mu.Unlock()
	e.SetRotateOnTimeout(true, 0)
	e.RestoreState(view, GenesisQC(), GenesisQC(), 0)
	e.SetFloorEntryMode(mode)
	if floor > 0 {
		e.SetOperatorVoteFloor(floor)
	}
	return e
}

// Point (5): epochs between the view and E.
func TestFloorEntryEpochSets(t *testing.T) {
	setup := newTestSetup(t, 7)
	const view, far = ViewNumber(30), ViewNumber(3008) // 3008: 15 epochs on
	other := newTestSetup(t, 7)

	// Fixed set (profile 1): the genesis set is carried across every
	// boundary; the set at E is that set, exactly.
	em := NewEpochManagerWithLength(setup.vs, feEpoch)
	em.SetFixedSet()
	e := feEngine(t, setup, em, view, far, FloorEntryDirect, true)
	if _, to, err := e.EnterOperatorFloor(); err != nil || to != far {
		t.Fatalf("fixed set: entered %d err %v, want %d", to, err, far)
	}
	if got, want := em.CurrentEpoch(), em.EpochForView(uint64(far)); got != want {
		t.Fatalf("fixed set: epoch %d at E, want %d", got, want)
	}
	if em.CurrentValidatorSet() != setup.vs {
		t.Fatal("fixed set: the set at E is not the genesis set")
	}
	if vs, ok := em.ExactValidatorSetForView(uint64(far)); !ok || vs != setup.vs {
		t.Fatal("fixed set: the set at E is not exact")
	}

	// Not fixed, E in a later epoch, nothing staged: the set there would
	// be carried forward on an assumption (not exact, aad18dceb): refused.
	em = NewEpochManagerWithLength(setup.vs, feEpoch)
	e = feEngine(t, setup, em, view, far, FloorEntryDirect, false)
	if from, to, err := e.EnterOperatorFloor(); !errors.Is(err, ErrFloorEntryEpoch) || to != from || e.CurrentView() != view {
		t.Fatalf("carried epochs: err %v, view %d, want ErrFloorEntryEpoch at %d", err, e.CurrentView(), view)
	}
	if em.CurrentEpoch() != 0 {
		t.Fatalf("refused entry moved the epoch to %d", em.CurrentEpoch())
	}

	// Not fixed, E in the current epoch, a set change staged: refused.
	em = NewEpochManagerWithLength(setup.vs, feEpoch)
	em.StageNextEpoch(other.validators, other.f)
	e = feEngine(t, setup, em, view, 160, FloorEntryDirect, false)
	if _, _, err := e.EnterOperatorFloor(); !errors.Is(err, ErrFloorEntryEpoch) || e.CurrentView() != view {
		t.Fatalf("staged change: err %v view %d", err, e.CurrentView())
	}

	// Not fixed, same epoch, nothing staged: entered.
	em = NewEpochManagerWithLength(setup.vs, feEpoch)
	e = feEngine(t, setup, em, view, 160, FloorEntryDirect, false)
	if _, to, err := e.EnterOperatorFloor(); err != nil || to != 160 {
		t.Fatalf("same epoch: entered %d err %v", to, err)
	}

	// Through the service: the refusal fails the start.
	db := memdb.NewTestDB(t)
	em = NewEpochManagerWithLength(setup.vs, feEpoch)
	e = feEngine(t, setup, em, view, 0, FloorEntryOff, false)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Service{engine: &HotStuff{engine: e, dataDir: t.TempDir()}, db: db, ctx: ctx, cancel: cancel}
	f := uint64(far)
	if err := s.SetOperatorVoteFloor(f); err != nil {
		t.Fatal(err)
	}
	s.SetFloorEntryMode(FloorEntryDirect)
	if err := s.recoverState(); !errors.Is(err, ErrFloorEntryEpoch) {
		t.Fatalf("service start: %v, want ErrFloorEntryEpoch", err)
	}
}

// Point (4): only the operator knob of this start enters. A journalled
// floor, a V14-1 floor and peers' Timeouts never do.
func TestFloorEntryOperatorOnly(t *testing.T) {
	setup := newTestSetup(t, 7)
	newEM := func() *EpochManager {
		em := NewEpochManagerWithLength(setup.vs, feEpoch)
		em.SetFixedSet()
		return em
	}
	const view, F = ViewNumber(30), ViewNumber(1008)

	// A journalled floor.
	e := feEngine(t, setup, newEM(), view, 0, FloorEntryDirect, true)
	e.RestoreVoteFloor(F, false)
	if _, to, err := e.EnterOperatorFloor(); err != nil || to != view {
		t.Fatalf("journalled floor entered %d (err %v)", to, err)
	}

	// A V14-1 view-report floor.
	e = feEngine(t, setup, newEM(), view, 0, FloorEntryDirect, true)
	j := &dbVoteJournal{db: memdb.NewTestDB(t)}
	e.SetVoteJournal(j)
	e.StartNoJournalAbstain()
	if floor, set, err := e.SetViewReportFloorFrom(F, 0, nil); err != nil || !set || floor < F {
		t.Fatalf("view-report floor %d set %v err %v", floor, set, err)
	}
	if _, to, err := e.EnterOperatorFloor(); err != nil || to != view {
		t.Fatalf("view-report floor entered %d (err %v)", to, err)
	}

	// Peers' Timeouts at the far view (f + 1 = 3 senders) move nothing.
	for i := 1; i <= 3; i++ {
		tm := &TimeoutMessage{View: F, HighQC: GenesisQC(), Sender: ValidatorIndex(i),
			Signature: setup.keys[i].Sign(e.timeoutSigningMessage(F)).Marshal()}
		_ = p1Deliver(e, MsgTimeout, tm)
	}
	if e.CurrentView() != view {
		t.Fatalf("peer Timeouts at %d moved the node to %d", F, e.CurrentView())
	}

	// Through the service: a floor journalled by an earlier operator start
	// (switch off) does not enter on a start without the knob; the knob
	// in this start does.
	db := memdb.NewTestDB(t)
	start := func(floor *uint64, mode FloorEntryMode) *ConsensusEngine {
		e, _, s := feMember(t, setup, 0, db, floor, mode)
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		e.SetVoteJournal(s)
		return e
	}
	f := uint64(F)
	if e := start(&f, FloorEntryOff); e.CurrentView() >= F || feFloor(e) != F {
		t.Fatalf("switch off: view %d floor %d", e.CurrentView(), feFloor(e))
	}
	if e := start(nil, FloorEntryDirect); e.CurrentView() >= F {
		t.Fatalf("journalled floor without the knob entered: view %d", e.CurrentView())
	}
	if e := start(&f, FloorEntryDirect); e.CurrentView() != F {
		t.Fatalf("operator knob did not enter: view %d", e.CurrentView())
	}
}

// The fallback: below the floor the timer is the base, whatever c is;
// at and above it the back-off applies again; the switch off backs off.
func TestFloorEntryFixedBaseTimer(t *testing.T) {
	setup := newTestSetup(t, 7) // g = min(f + 1, 3) = 3
	arm := func(mode FloorEntryMode, view ViewNumber) time.Duration {
		em := NewEpochManagerWithLength(setup.vs, feEpoch)
		em.SetFixedSet()
		e := feEngine(t, setup, em, view, 100, mode, false)
		e.mu.Lock()
		defer e.mu.Unlock()
		e.roundState.consecutiveTimeouts = 9 // 2^(9/3) = 8 x base
		e.resetPacemaker(view)
		return e.pacemaker.Remaining()
	}
	within := func(d, want time.Duration) bool { return d <= want && d > want-200*time.Millisecond }
	if d := arm(FloorEntryFixedBase, 50); !within(d, time.Second) {
		t.Fatalf("fixed-base below the floor: %v, want the base 1s", d)
	}
	if d := arm(FloorEntryFixedBase, 150); !within(d, 8*time.Second) {
		t.Fatalf("fixed-base above the floor: %v, want 8s", d)
	}
	if d := arm(FloorEntryOff, 50); !within(d, 8*time.Second) {
		t.Fatalf("switch off below the floor: %v, want 8s", d)
	}
}

// pinDecodeViewFloor reads view and vote floor from a record exactly as
// the pin 3fc75ccb's decodeConsensusStateV2 does (magic, fixed header, two
// length-prefixed QCs, highest_timeout_view, vote_floor + flags); the
// fields after them are not needed for these two.
func pinDecodeViewFloor(t *testing.T, val []byte) (view, floor ViewNumber) {
	t.Helper()
	if !bytes.HasPrefix(val, []byte("N42HSSv2")) || len(val) < consensusStateHeaderV2+8 {
		t.Fatalf("not a v2 record (%d bytes)", len(val))
	}
	view = binary.LittleEndian.Uint64(val[8:])
	pos := consensusStateHeaderV2
	for range 2 { // locked_qc, committed_qc
		n := int(binary.LittleEndian.Uint32(val[pos:]))
		pos += 4 + n
	}
	pos += 8 // highest_timeout_view
	if len(val)-pos < 9 {
		t.Fatalf("record has no vote_floor field")
	}
	return view, binary.LittleEndian.Uint64(val[pos:])
}

// (A): the record a floor entry leaves carries the entered view and the
// floor in the fields the pin reads (View, VoteFloor); no new field. With
// FLOOR_ENTRY_PIN_RECORD set, the raw record is written there for the
// pin's own decoder.
func TestFloorEntryRecordPinLayout(t *testing.T) {
	setup := newTestSetup(t, 7)
	db := memdb.NewTestDB(t)
	const F = ViewNumber(14_744_488)
	f := uint64(F)
	e, _, s := feMember(t, setup, 0, db, &f, FloorEntryDirect)
	e.RestoreState(14_741_721, GenesisQC(), GenesisQC(), 7)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	E := feRule.FloorEntryView(F)
	var raw []byte
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		v, err := tx.GetOne(modules.HotStuffState, hotstuffStateKey)
		raw = bytes.Clone(v)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	view, floor := pinDecodeViewFloor(t, raw)
	if view < E || floor < F {
		t.Fatalf("pin layout: view %d floor %d, want >= %d / >= %d", view, floor, E, F)
	}
	st := loadState(t, db)
	if st.View != view || st.VoteFloor != floor || st.VoteFloorPending || st.ConsecutiveTimeouts != 0 {
		t.Fatalf("current decoder: %+v", st)
	}
	if p := os.Getenv("FLOOR_ENTRY_PIN_RECORD"); p != "" {
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// One WARN line per entry, naming F, E and the mode; none when nothing is
// entered (switch off, a second start at E, a refused entry).
func TestFloorEntryLogsOneLine(t *testing.T) {
	type line struct {
		mode     FloorEntryMode
		floor, e ViewNumber
	}
	var lines []line
	prev := logFloorEntry
	logFloorEntry = func(mode FloorEntryMode, floor, entry, _, _, _ ViewNumber) {
		lines = append(lines, line{mode, floor, entry})
	}
	t.Cleanup(func() { logFloorEntry = prev })

	setup := newTestSetup(t, 7)
	db := memdb.NewTestDB(t)
	start := func(floor uint64, mode FloorEntryMode) {
		e, _, s := feMember(t, setup, 0, db, &floor, mode)
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		e.SetVoteJournal(s)
	}
	start(395, FloorEntryOff)
	if len(lines) != 0 {
		t.Fatalf("switch off logged %v", lines)
	}
	start(395, FloorEntryDirect)
	if len(lines) != 1 || lines[0] != (line{FloorEntryDirect, 395, 400}) {
		t.Fatalf("entry logged %v, want one line F 395 E 400 mode direct", lines)
	}
	start(395, FloorEntryDirect) // already at E: no second line
	if len(lines) != 1 {
		t.Fatalf("restart at E logged again: %v", lines)
	}
}

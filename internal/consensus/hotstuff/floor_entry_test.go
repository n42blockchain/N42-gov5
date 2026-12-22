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
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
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

	// Epochs of 1000 views, so a cutover-size gap (>= FloorEntryMinGap)
	// fits in the current epoch. A set change staged: refused.
	const long, inEpoch = 1000, ViewNumber(400)
	em = NewEpochManagerWithLength(setup.vs, long)
	em.StageNextEpoch(other.validators, other.f)
	e = feEngine(t, setup, em, view, inEpoch, FloorEntryDirect, false)
	if _, _, err := e.EnterOperatorFloor(); !errors.Is(err, ErrFloorEntryEpoch) || e.CurrentView() != view {
		t.Fatalf("staged change: err %v view %d", err, e.CurrentView())
	}

	// Not fixed, same epoch, nothing staged: entered.
	em = NewEpochManagerWithLength(setup.vs, long)
	e = feEngine(t, setup, em, view, inEpoch, FloorEntryDirect, false)
	if _, to, err := e.EnterOperatorFloor(); err != nil || to != inEpoch {
		t.Fatalf("same epoch: entered %d err %v", to, err)
	}

	// Through the service: the refusal fails the start.
	db := memdb.NewTestDB(t)
	feSeed(t, db, view)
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

// feSeed writes the consensus record a member carries in a copy of the
// source datadir (view, genesis lock): the start is not journal-less.
func feSeed(t *testing.T, db kv.RwDB, view ViewNumber) {
	t.Helper()
	saveState(t, db, &ConsensusState{View: view, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
}

// feFixedEM is a fixed-set epoch manager of setup (profile 1).
func feFixedEM(setup *testSetup) *EpochManager {
	em := NewEpochManagerWithLength(setup.vs, feEpoch)
	em.SetFixedSet()
	return em
}

// Point (4): only the operator knob of this start enters. A journalled
// floor, a V14-1 floor and peers' Timeouts never do.
func TestFloorEntryOperatorOnly(t *testing.T) {
	setup := newTestSetup(t, 7)
	const view, F = ViewNumber(30), ViewNumber(1008)

	// A journalled floor.
	e := feEngine(t, setup, feFixedEM(setup), view, 0, FloorEntryDirect, true)
	e.RestoreVoteFloor(F, false)
	if _, to, err := e.EnterOperatorFloor(); err != nil || to != view {
		t.Fatalf("journalled floor entered %d (err %v)", to, err)
	}

	// A V14-1 view-report floor.
	e = feEngine(t, setup, feFixedEM(setup), view, 0, FloorEntryDirect, true)
	j := &dbVoteJournal{db: memdb.NewTestDB(t)}
	e.SetVoteJournal(j)
	e.StartNoJournalAbstain()
	if floor, set, err := e.SetViewReportFloorFrom(F, 0, nil); err != nil || !set || floor < F {
		t.Fatalf("view-report floor %d set %v err %v", floor, set, err)
	}
	if _, to, err := e.EnterOperatorFloor(); err != nil || to != view {
		t.Fatalf("view-report floor entered %d (err %v)", to, err)
	}

	// Through the service: a floor journalled by an earlier operator start
	// (switch off) does not enter on a start without the knob; a higher
	// knob in this start does.
	db := memdb.NewTestDB(t)
	start := func(floor *uint64, mode FloorEntryMode) (*ConsensusEngine, error) {
		e, _, s := feMember(t, setup, 0, db, floor, mode)
		err := s.recoverState()
		e.SetVoteJournal(s)
		return e, err
	}
	f0, f := uint64(500), uint64(F)
	if e, err := start(&f0, FloorEntryOff); err != nil || e.CurrentView() >= ViewNumber(f0) || feFloor(e) != ViewNumber(f0) {
		t.Fatalf("switch off: view %d floor %d err %v", e.CurrentView(), feFloor(e), err)
	}
	if e, err := start(nil, FloorEntryDirect); err != nil || e.CurrentView() >= ViewNumber(f0) {
		t.Fatalf("journalled floor without the knob entered: view %d err %v", e.CurrentView(), err)
	}
	if e, err := start(&f, FloorEntryDirect); err != nil || e.CurrentView() != F {
		t.Fatalf("operator knob did not enter: view %d err %v", e.CurrentView(), err)
	}
}

// N4: peers' Timeouts inside the 50-view window move a node with the
// switch on and an operator floor only through the ordinary weak-sync
// join (f + 1 senders, with a JC), to their view, never to E; f senders
// move nothing.
func TestFloorEntryPeerTimeoutsInWindow(t *testing.T) {
	setup := newTestSetup(t, 7) // f = 2
	const view, F, peerView = ViewNumber(30), ViewNumber(1008), ViewNumber(60)
	e := feEngine(t, setup, feFixedEM(setup), view, F, FloorEntryDirect, true)
	send := func(i int) {
		tm := &TimeoutMessage{View: peerView, HighQC: GenesisQC(), Sender: ValidatorIndex(i),
			Signature: setup.keys[i].Sign(e.timeoutSigningMessage(peerView)).Marshal()}
		if err := p1Deliver(e, MsgTimeout, tm); err != nil {
			t.Fatalf("deliver Timeout of %d: %v", i, err)
		}
	}
	send(1)
	send(2)
	if got := e.CurrentView(); got != view {
		t.Fatalf("f peer Timeouts moved the node to %d", got)
	}
	send(3)
	if got := e.CurrentView(); got != peerView {
		t.Fatalf("f + 1 peer Timeouts at %d: node at %d, want the ordinary join to %d (not E = %d)", peerView, got, peerView, F)
	}
	if floor := feFloor(e); floor != F {
		t.Fatalf("floor %d after the join, want the operator floor %d", floor, F)
	}
	// The join started the engine: a direct entry is now refused.
	if _, _, err := e.EnterOperatorFloor(); !errors.Is(err, ErrFloorEntryStarted) {
		t.Fatalf("entry after events: %v, want ErrFloorEntryStarted", err)
	}
}

// S1 / N1: the three structural refusals of a direct entry, each failing
// the start (service) or returned by the engine, with nothing moved.
func TestFloorEntryRefusals(t *testing.T) {
	setup := newTestSetup(t, 7)

	// One-shot: the journal already holds a floor >= F.
	db := memdb.NewTestDB(t)
	feSeed(t, db, 1)
	start := func(floor uint64, mode FloorEntryMode) (*ConsensusEngine, error) {
		e, _, s := feMember(t, setup, 0, db, &floor, mode)
		err := s.recoverState()
		e.SetVoteJournal(s)
		return e, err
	}
	if e, err := start(1008, FloorEntryDirect); err != nil || e.CurrentView() != 1008 {
		t.Fatalf("first entry: view %d err %v", e.CurrentView(), err)
	}
	if _, err := start(1008, FloorEntryDirect); !errors.Is(err, ErrFloorEntryRepeat) {
		t.Fatalf("second start with the same F: %v, want ErrFloorEntryRepeat", err)
	}
	if _, err := start(1000, FloorEntryDirect); !errors.Is(err, ErrFloorEntryRepeat) {
		t.Fatalf("second start with a lower F: %v, want ErrFloorEntryRepeat", err)
	}
	db2 := memdb.NewTestDB(t)
	feSeed(t, db2, 1)
	e, _, s := feMember(t, setup, 0, db2, new(uint64), FloorEntryOff)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	e, _, s = feMember(t, setup, 0, db2, func() *uint64 { v := uint64(504); return &v }(), FloorEntryOff)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	// Switch off: the floor reaches the journal with the first record the
	// node writes (its first Timeout).
	e.SetVoteJournal(s)
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	if st := loadState(t, db2); st.VoteFloor != 504 {
		t.Fatalf("journal floor %d, want 504", st.VoteFloor)
	}
	e, _, s = feMember(t, setup, 0, db2, func() *uint64 { v := uint64(504); return &v }(), FloorEntryDirect)
	if err := s.recoverState(); !errors.Is(err, ErrFloorEntryRepeat) || e.CurrentView() >= 504 {
		t.Fatalf("direct after an off start with the same F: %v view %d", err, e.CurrentView())
	}

	// Gap: E - view < FloorEntryMinGap (an R5-size floor, ~20 views up).
	for _, c := range []struct{ view, floor ViewNumber }{
		{1000, 1024}, // R5: network + ~20
		{1000, 1192}, // E - view = 192 < 200
		{999, 1000},  // one view up
	} {
		e := feEngine(t, setup, feFixedEM(setup), c.view, c.floor, FloorEntryDirect, true)
		if _, to, err := e.EnterOperatorFloor(); !errors.Is(err, ErrFloorEntryGap) || to != c.view {
			t.Fatalf("view %d floor %d: to %d err %v, want ErrFloorEntryGap", c.view, c.floor, to, err)
		}
	}
	if e := feEngine(t, setup, feFixedEM(setup), 1000, 1200, FloorEntryDirect, true); func() error {
		_, _, err := e.EnterOperatorFloor()
		return err
	}() != nil {
		t.Fatal("E - view = 200 refused")
	}

	// Past: the member is already at or past E (its own error, not a gap).
	for _, v := range []ViewNumber{1008, 1200} {
		e := feEngine(t, setup, feFixedEM(setup), v, 1008, FloorEntryDirect, true)
		if _, to, err := e.EnterOperatorFloor(); !errors.Is(err, ErrFloorEntryPast) || to != v {
			t.Fatalf("view %d floor 1008: to %d err %v, want ErrFloorEntryPast", v, to, err)
		}
	}

	// Not started: once the engine handled an event the entry is refused.
	e = feEngine(t, setup, feFixedEM(setup), 30, 1008, FloorEntryDirect, true)
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	if _, to, err := e.EnterOperatorFloor(); !errors.Is(err, ErrFloorEntryStarted) || to != 30 {
		t.Fatalf("after a timer expiry: to %d err %v, want ErrFloorEntryStarted", to, err)
	}
}

// R1: a direct start without a consensus record is refused unless it is a
// CP1 snapshot start (then the start view is q + 1 and the gap rule
// applies). With a record (the source-datadir copy) it enters.
func TestFloorEntryNoJournalStart(t *testing.T) {
	setup := newTestSetup(t, 7)
	f := uint64(1008)
	start := func(db kv.RwDB) (*ConsensusEngine, error) {
		e, _, s := feMember(t, setup, 0, db, &f, FloorEntryDirect)
		return e, s.recoverState()
	}
	// Journal-less, not CP1 (genesis sync, wiped datadir): refused.
	db := memdb.NewTestDB(t)
	if e, err := start(db); !errors.Is(err, ErrFloorEntryNoJournal) || e.CurrentView() >= 1008 {
		t.Fatalf("journal-less start: view %d err %v, want ErrFloorEntryNoJournal", e.CurrentView(), err)
	}
	// Journal-less CP1 start, q = 600: starts at q + 1, E - 601 = 407 >= 200, enters.
	db = memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error { return WriteCP1AnchorView(tx, 600) }); err != nil {
		t.Fatal(err)
	}
	if e, err := start(db); err != nil || e.CurrentView() != 1008 {
		t.Fatalf("CP1 start: view %d err %v, want 1008", e.CurrentView(), err)
	}
	// Journal-less CP1 start, q = 900: q + 1 is 107 below E, refused as a gap.
	db = memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error { return WriteCP1AnchorView(tx, 900) }); err != nil {
		t.Fatal(err)
	}
	if _, err := start(db); !errors.Is(err, ErrFloorEntryGap) {
		t.Fatalf("CP1 start near E: %v, want ErrFloorEntryGap", err)
	}
	// The record of one start without a floor (abstaining): refused, and the
	// record keeps its view and its mark.
	db = memdb.NewTestDB(t)
	saveState(t, db, &ConsensusState{View: 30, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloorPending: true})
	if e, err := start(db); !errors.Is(err, ErrFloorEntryNoJournal) || e.CurrentView() >= 1008 {
		t.Fatalf("abstaining record: view %d err %v, want ErrFloorEntryNoJournal", e.CurrentView(), err)
	}
	if st := am43Load(t, &Service{db: db}); st.View != 30 || !st.VoteFloorPending || st.VoteFloor != 0 {
		t.Fatalf("record after the refusal: view %d floor %d pending %v", st.View, st.VoteFloor, st.VoteFloorPending)
	}
	// With a record (the source copy): enters.
	db = memdb.NewTestDB(t)
	feSeed(t, db, 30)
	if e, err := start(db); err != nil || e.CurrentView() != 1008 {
		t.Fatalf("start with a record: view %d err %v", e.CurrentView(), err)
	}
}

// TestFloorEntrySeparateVoteStore: a direct entry with a separate vote store
// that alone holds the last vote, as after a kill. The next start, without the
// flag, finds E, the floor E and the vote, also when the entry start stopped
// after its write to the main store and before the vote store was seeded.
func TestFloorEntrySeparateVoteStore(t *testing.T) {
	setup := newTestSetup(t, 7)
	f, voted := uint64(1008), types.Hash{0x40}
	for _, seeded := range []bool{false, true} {
		t.Run(fmt.Sprintf("seeded %v", seeded), func(t *testing.T) {
			db, path := memdb.NewTestDB(t), filepath.Join(t.TempDir(), "votes")
			feSeed(t, db, 30)
			start := func(floor *uint64, mode FloorEntryMode, seed bool) (*ConsensusEngine, *Service) {
				e, _, s := feMember(t, setup, 0, db, floor, mode)
				if err := s.ConfigureVoteStore(path, types.Hash{42}, true); err != nil {
					t.Fatal(err)
				}
				if err := s.openVoteStore(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(s.closeVoteStore)
				if err := s.recoverState(); err != nil {
					t.Fatal(err)
				}
				if seed {
					if err := s.seedVoteStore(); err != nil {
						t.Fatal(err)
					}
				}
				return e, s
			}
			e, s := start(nil, FloorEntryOff, true)
			e.mu.Lock()
			st := e.snapshotState()
			e.mu.Unlock()
			st.View, st.LastVotedView, st.LastVotedHash = 40, 40, voted
			if err := s.JournalVote(st); err != nil {
				t.Fatal(err)
			}
			s.closeVoteStore()

			e, s = start(&f, FloorEntryDirect, seeded)
			if e.CurrentView() != 1008 {
				t.Fatalf("view %d after the entry, want 1008", e.CurrentView())
			}
			s.closeVoteStore()

			e, _ = start(nil, FloorEntryOff, true)
			e.mu.Lock()
			view, _, _, _ := e.roundState.VoteCommitments()
			e.mu.Unlock()
			if floor, pending := e.VoteFloor(); e.CurrentView() != 1008 || floor != 1008 || pending || view != 40 {
				t.Fatalf("restart: view %d floor %d pending %v last vote in view %d, want 1008 1008 false 40",
					e.CurrentView(), floor, pending, view)
			}
		})
	}
}

// S2: the fallback on the production arm paths. A view entered through
// advanceToView arms resetPacemakerOnEntry -> armAnchored (AM46a, with the
// slot anchor wired): at or below E = FloorEntryView(F) (F = 100 is not a
// tenure multiple, E = 104) the timeout term is the base whatever c is;
// above E the back-off returns; with the switch off it backs off. rearmBase (after the node's own Timeout) is the base
// in every mode.
func TestFloorEntryFixedBaseTimer(t *testing.T) {
	setup := newTestSetup(t, 7) // g = min(f + 1, 3) = 3
	const (
		F          = ViewNumber(100)
		intervalMs = 8000
		genesis    = 1_700_000_000 // s
	)
	entry := time.UnixMilli(genesis*1000 + 123_456_789)
	arm := func(mode FloorEntryMode, view ViewNumber) (time.Time, time.Time) {
		em := feFixedEM(setup)
		e := feEngine(t, setup, em, view-1, F, mode, true)
		e.SetProfile1ViewTimer(genesis, intervalMs, nil)
		e.mu.Lock()
		defer e.mu.Unlock()
		e.p1Timer.now = func() time.Time { return entry }
		e.roundState.SetConsecutiveTimeouts(9) // 2^(9/3) = 8 x base
		if err := e.advanceToView(view); err != nil {
			t.Fatal(err)
		}
		onEntry := e.pacemaker.Deadline()
		e.rearmBase(view)
		return onEntry, e.pacemaker.Deadline()
	}
	want := func(c uint32) time.Time {
		p := NewPacemaker(1000, 10000)
		p.SetCommitteeSize(7)
		tMs := uint64(p.TimeoutDuration(c).Milliseconds())
		anchor := params.Profile1ViewAnchorMs(genesis, intervalMs, 0, uint64(entry.UnixMilli()))
		d, _, _ := params.Profile1AM46aDeadlineMs(uint64(entry.UnixMilli()), anchor, tMs, intervalMs, 1000)
		return time.UnixMilli(int64(d))
	}
	for _, c := range []struct {
		mode FloorEntryMode
		view ViewNumber
		c    uint32
	}{
		{FloorEntryFixedBase, 50, 0},
		{FloorEntryFixedBase, F, 0},
		{FloorEntryFixedBase, F + 4, 0}, // E, the last walk view: still the base
		{FloorEntryFixedBase, F + 5, 9},
		{FloorEntryOff, 50, 9},
	} {
		onEntry, rearm := arm(c.mode, c.view)
		if w := want(c.c); !onEntry.Equal(w) {
			t.Fatalf("%v view %d: entry arm %v, want the AM46a deadline with c = %d (%v)", c.mode, c.view, onEntry, c.c, w)
		}
		if d := time.Until(rearm); d > time.Second || d < time.Second-200*time.Millisecond {
			t.Fatalf("%v view %d: rearmBase %v from now, want the base 1s", c.mode, c.view, d)
		}
	}
	// A journalled floor alone does not switch the back-off off.
	e := feEngine(t, setup, feFixedEM(setup), 49, 0, FloorEntryFixedBase, true)
	e.RestoreVoteFloor(F, false)
	e.mu.Lock()
	e.roundState.SetConsecutiveTimeouts(9)
	got := e.timerTimeouts(50)
	e.mu.Unlock()
	if got != 9 {
		t.Fatalf("journalled floor only: timer c %d, want 9 (back-off kept)", got)
	}
}

// (A): the record a floor entry leaves carries the entered view and the
// floor in the fields the pin reads (View, VoteFloor); no new field. It is
// decoded with the pin's own decoder (floor_entry_pin_decoder_test.go).
func TestFloorEntryRecordPinLayout(t *testing.T) {
	setup := newTestSetup(t, 7)
	db := memdb.NewTestDB(t)
	const F = ViewNumber(14_744_488)
	f := uint64(F)
	feSeed(t, db, 14_741_721) // the t-final record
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
	pin := pinDecode(t, raw)
	if pin.View != E || pin.VoteFloor != E || pin.VoteFloorPending {
		t.Fatalf("pin decoder: view %d floor %d pending %v, want %d / %d", pin.View, pin.VoteFloor, pin.VoteFloorPending, E, E)
	}
	st := loadState(t, db)
	if st.View != pin.View || st.VoteFloor != pin.VoteFloor || st.VoteFloorPending || st.ConsecutiveTimeouts != 0 {
		t.Fatalf("current decoder: %+v", st)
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
	start := func(floor uint64, mode FloorEntryMode) error {
		e, _, s := feMember(t, setup, 0, db, &floor, mode)
		err := s.recoverState()
		e.SetVoteJournal(s)
		return err
	}
	if err := start(0, FloorEntryOff); err != nil || len(lines) != 0 {
		t.Fatalf("switch off: err %v logged %v", err, lines)
	}
	if err := start(395, FloorEntryDirect); err != nil || len(lines) != 1 || lines[0] != (line{FloorEntryDirect, 395, 400}) {
		t.Fatalf("entry: err %v logged %v, want one line F 395 E 400 mode direct", err, lines)
	}
	if err := start(395, FloorEntryDirect); !errors.Is(err, ErrFloorEntryRepeat) || len(lines) != 1 {
		t.Fatalf("restart at E: err %v, logged %v", err, lines)
	}
}

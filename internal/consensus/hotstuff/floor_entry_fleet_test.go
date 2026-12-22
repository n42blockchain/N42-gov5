// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Floor entry in an in-process fleet: seven profile-1 members (tenure 8,
// rotate-on-timeout, epochs of 200 views, fixed genesis set), each behind
// its own Service over its own store, so every start goes through
// Service.recoverState (applyVoteFloor, applyFloorEntry) exactly as a node
// start does. Messages are routed by p1Smoke; a timer expiry is
// timeoutNow on every live member. No network, no clock.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

const (
	feTenure = 8
	feEpoch  = 200
)

// feSig is one message a member signed: kind and view.
type feSig struct {
	kind string
	view ViewNumber
}

// feFleet is a p1Smoke whose members run behind Services over stores
// that survive a restart.
type feFleet struct {
	*p1Smoke
	dbs  []kv.RwDB
	svcs []*Service
	// signed[i] lists what member i signed since the last resetSigned.
	signed [][]feSig
	// tcViews is every TC view seen on the wire (NewView, HighTC).
	tcViews map[ViewNumber]bool
	// proposals and newViews keep the first of each per view.
	proposals map[ViewNumber]*Proposal
	newViews  map[ViewNumber]*NewViewMsg
}

func newFEFleet(t *testing.T, n int) *feFleet {
	t.Helper()
	f := &feFleet{
		p1Smoke: &p1Smoke{
			t: t, setup: newTestSetup(t, n),
			parent: map[types.Hash]types.Hash{}, txs: map[types.Hash]int{}, view: map[types.Hash]ViewNumber{},
			proposed: map[ViewNumber]bool{},
		},
		tcViews: map[ViewNumber]bool{}, proposals: map[ViewNumber]*Proposal{}, newViews: map[ViewNumber]*NewViewMsg{},
	}
	for i := 0; i < n; i++ {
		f.dbs = append(f.dbs, memdb.NewTestDB(t))
		f.engines = append(f.engines, nil)
		f.chans = append(f.chans, nil)
		f.svcs = append(f.svcs, nil)
		f.commits = append(f.commits, nil)
		f.seen = append(f.seen, map[types.Hash]bool{})
		f.signed = append(f.signed, nil)
	}
	f.onRoute = f.observe
	return f
}

// start builds member i's engine and service over its store and recovers
// it, with the operator floor (nil: unset) and the floor-entry mode. It
// returns the recovery error.
func (f *feFleet) start(i int, floor *uint64, mode FloorEntryMode) error {
	f.t.Helper()
	e, out, s := feMember(f.t, f.setup, i, f.dbs[i], floor, mode)
	err := s.recoverState()
	e.SetVoteJournal(s)
	f.engines[i], f.chans[i], f.svcs[i] = e, out, s
	return err
}

// feMember is member i of setup on the chain94 rule shape, behind a Service
// over db, with floor and mode applied as node start applies them.
func feMember(t *testing.T, setup *testSetup, i int, db kv.RwDB, floor *uint64, mode FloorEntryMode) (*ConsensusEngine, chan EngineOutput, *Service) {
	t.Helper()
	em := NewEpochManagerWithLength(setup.vs, feEpoch)
	em.SetFixedSet()
	out := make(chan EngineOutput, 1<<14)
	e := NewConsensusEngineWithEpochManager(ValidatorIndex(i), setup.keys[i], em, 1000, 10000, out)
	e.SetSelfAddress(setup.validators[i].Address)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	e.mu.Lock()
	e.leaderTenure = feTenure
	e.mu.Unlock()
	e.SetRotateOnTimeout(true, 0)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Service{engine: &HotStuff{engine: e, dataDir: t.TempDir()}, db: db, ctx: ctx, cancel: cancel}
	e.SetRestoreFailureSink(s.restoreFailureSink)
	if floor != nil {
		if err := s.SetOperatorVoteFloor(*floor); err != nil {
			t.Fatal(err)
		}
	}
	s.SetFloorEntryMode(mode)
	return e, out, s
}

// observe records what the sender signed and every TC view on the wire,
// and every production step it asked for: a speculative build or a rebuild
// for a view, or a view entered as its leader with production allowed (the
// service's build trigger runs the same ProductionRefused gate).
func (f *feFleet) observe(from int, o EngineOutput) {
	switch o.Type {
	case OutputSpeculativeBuild, OutputRebuild:
		f.signed[from] = append(f.signed[from], feSig{"production", o.View})
	case OutputViewChanged:
		e := f.engines[from]
		if LeaderForViewWithTenure(o.View, f.setup.vs, feTenure) == ValidatorIndex(from) && e.ProductionRefused(o.View) == "" {
			f.signed[from] = append(f.signed[from], feSig{"production", o.View})
		}
	}
	if o.Message == nil || (o.Type != OutputBroadcast && o.Type != OutputSendToValidator) {
		return
	}
	add := func(kind string, signer ValidatorIndex, v ViewNumber) {
		if int(signer) == from {
			f.signed[from] = append(f.signed[from], feSig{kind, v})
		}
	}
	switch p := o.Message.Payload.(type) {
	case *Vote:
		add("vote", p.Voter, p.View)
		f.noteTC(p.HighTC)
	case *CommitVote:
		add("commit-vote", p.Voter, p.View)
		f.noteTC(p.HighTC)
	case *TimeoutMessage:
		add("timeout", p.Sender, p.View)
		f.noteTC(p.HighTC)
	case *Proposal:
		add("proposal", p.Proposer, p.View)
		if f.proposals[p.View] == nil {
			f.proposals[p.View] = p
		}
	case *NewViewMsg:
		add("newview", p.Leader, p.View)
		f.noteTC(&p.TimeoutCert)
		if f.newViews[p.View] == nil {
			f.newViews[p.View] = p
		}
	}
}

func (f *feFleet) noteTC(tc *TimeoutCertificate) {
	if tc != nil && tc.View > 0 {
		f.tcViews[tc.View] = true
	}
}

func (f *feFleet) resetSigned() {
	for i := range f.signed {
		f.signed[i] = nil
	}
	f.tcViews = map[ViewNumber]bool{}
	f.proposals, f.newViews = map[ViewNumber]*Proposal{}, map[ViewNumber]*NewViewMsg{}
}

// assertNoProductionBelow checks that member i holds no seal reservation
// below v and that its production gate refuses v - 1 (the seal
// reservation of a block for v - 1 is refused and writes nothing).
func (f *feFleet) assertNoProductionBelow(i int, v ViewNumber) {
	f.t.Helper()
	e := f.engines[i]
	e.mu.Lock()
	reserved := e.sealReservedView
	e.mu.Unlock()
	if reserved != 0 && reserved < v {
		f.t.Fatalf("node %d holds a seal reservation for view %d < %d", i, reserved, v)
	}
	if r := e.ProductionRefused(v - 1); r == "" {
		f.t.Fatalf("node %d may still produce in view %d < %d", i, v-1, v)
	}
	if r := e.ReserveSealedBlock(v-1, types.Hash{0xFE}); r == "" {
		f.t.Fatalf("node %d reserved a sealed block for view %d < %d", i, v-1, v)
	}
}

// signedBelow lists what member i signed in a view < v.
func (f *feFleet) signedBelow(i int, v ViewNumber) []string {
	var out []string
	for _, s := range f.signed[i] {
		if s.view < v {
			out = append(out, fmt.Sprintf("%s@%d", s.kind, s.view))
		}
	}
	return out
}

// tcsIn counts the TC views seen in [lo, hi].
func (f *feFleet) tcsIn(lo, hi ViewNumber) int {
	n := 0
	for v := range f.tcViews {
		if v >= lo && v <= hi {
			n++
		}
	}
	return n
}

// reimport stands in for block sync after a restart: member i re-imports
// every block the fleet built, in view order.
func (f *feFleet) reimport(i int) {
	known := make([]types.Hash, 0, len(f.parent))
	for h := range f.parent {
		known = append(known, h)
	}
	sort.Slice(known, func(a, b int) bool { return f.view[known[a]] < f.view[known[b]] })
	for _, h := range known {
		f.imported(i, h)
	}
	f.pump()
}

// committedAtOrAbove reports the view of the first block member i
// committed at a view >= v, if any.
func (f *feFleet) committedAtOrAbove(i int, v ViewNumber) (ViewNumber, bool) {
	for _, h := range f.commits[i] {
		if f.view[h] >= v {
			return f.view[h], true
		}
	}
	return 0, false
}

// timeoutLive fires the view timer of the listed members.
func (f *feFleet) timeoutLive(members []int) {
	f.t.Helper()
	for _, i := range members {
		if err := timeoutNow(f.engines[i]); err != nil {
			f.t.Fatalf("node %d timeout: %v", i, err)
		}
	}
	f.pump()
}

// stepLive is p1Smoke.step over the listed members only.
func (f *feFleet) stepLive(members []int) {
	f.t.Helper()
	if f.propose() {
		return
	}
	f.timeoutLive(members)
}

func feAll(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// feWarm starts a genesis fleet (operator floor 0, switch off) and runs it
// until every member committed at least three blocks. Then plan, given the
// highest view reached, names each member's restart floor and mode (a nil
// floor restarts without the knob, a member < 0 floor... see feRestart),
// every member restarts with them and re-imports the blocks.
func feWarm(t *testing.T, n int, plan func(before ViewNumber) ([]*uint64, []FloorEntryMode)) (*feFleet, ViewNumber) {
	t.Helper()
	f := newFEFleet(t, n)
	for i := 0; i < n; i++ {
		if err := f.start(i, new(uint64), FloorEntryOff); err != nil {
			t.Fatalf("node %d genesis start: %v", i, err)
		}
	}
	for step := 0; step < 400; step++ {
		done := true
		for i := 0; i < n; i++ {
			done = done && len(f.commits[i]) >= 3
		}
		if done {
			break
		}
		f.step(t)
	}
	for i := 0; i < n; i++ {
		if len(f.commits[i]) < 3 {
			t.Fatalf("warm-up: node %d committed %d blocks", i, len(f.commits[i]))
		}
	}
	before := ViewNumber(0)
	for _, e := range f.engines {
		before = max(before, e.CurrentView())
	}
	floors, modes := plan(before)
	// The record covers the restarts and the re-import (S3): anything a
	// member signs at recovery or on the replayed blocks counts.
	f.pump()
	f.resetSigned()
	for i := 0; i < n; i++ {
		if err := f.start(i, floors[i], modes[i]); err != nil {
			t.Fatalf("node %d restart (floor %v, %v): %v", i, floors[i], modes[i], err)
		}
	}
	for i := 0; i < n; i++ {
		f.reimport(i)
	}
	return f, before
}

// feSame gives every member the same floor and mode.
func feSame(n int, floor uint64, mode FloorEntryMode) ([]*uint64, []FloorEntryMode) {
	floors := make([]*uint64, n)
	modes := make([]FloorEntryMode, n)
	for i := range floors {
		v := floor
		floors[i], modes[i] = &v, mode
	}
	return floors, modes
}

// feFloorAbove is a floor about gap views above view, a multiple of the
// tenure (as an operator picks it) and so not an epoch boundary.
func feFloorAbove(view ViewNumber, gap uint64) uint64 {
	return (uint64(view)+gap)/feTenure*feTenure + feTenure
}

// feWalk steps the listed members until member watch committed a block at
// a view >= target or limit steps ran. It returns the commit view and the
// steps taken.
func (f *feFleet) feWalk(members []int, watch int, target ViewNumber, limit int) (ViewNumber, int, bool) {
	for step := 0; step < limit; step++ {
		if v, ok := f.committedAtOrAbove(watch, target); ok {
			return v, step, true
		}
		f.stepLive(members)
	}
	v, ok := f.committedAtOrAbove(watch, target)
	return v, limit, ok
}

func feViews(f *feFleet) string {
	s := ""
	for i, e := range f.engines {
		s += fmt.Sprintf(" n%d=%d", i, e.CurrentView())
	}
	return s
}

// TestFloorEntryFleetDirect: seven members restart with the same floor F
// about 1,000 views (five epochs) above the fleet. With the switch on they
// enter E = FloorEntryView(F) at once, sign nothing below E (votes, commit
// votes, timeouts, proposals, NewViews, production), from the restart on,
// time out once at E, and the leader of VAT(E) proposes on TC(E): the
// first commit at or above F follows exactly one TC. Three floors: a
// multiple of the tenure (E = F), one that is not (E > F, the floor is
// raised to E), and an epoch boundary (E = F = 5*200 + 1).
func TestFloorEntryFleetDirect(t *testing.T) {
	cases := []struct {
		name  string
		floor func(before ViewNumber) ViewNumber
	}{
		{"tenure multiple", func(b ViewNumber) ViewNumber { return ViewNumber(feFloorAbove(b, 1000)) }},
		{"E above F", func(b ViewNumber) ViewNumber { return ViewNumber(feFloorAbove(b, 1000)) + 3 }},
		{"epoch boundary", func(ViewNumber) ViewNumber { return 5*feEpoch + 1 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { feRunDirect(t, c.floor) })
	}
}

func feRunDirect(t *testing.T, floorOf func(ViewNumber) ViewNumber) {
	const n = 7
	var F ViewNumber
	f, before := feWarm(t, n, func(before ViewNumber) ([]*uint64, []FloorEntryMode) {
		F = floorOf(before)
		return feSame(n, uint64(F), FloorEntryDirect)
	})
	rule := f.engines[0].EnterRule()
	E := rule.FloorEntryView(F)
	if E < F || (F%feTenure == 0 && E != F) {
		t.Fatalf("E = %d for F = %d", E, F)
	}
	for i, e := range f.engines {
		if got := e.CurrentView(); got != E {
			t.Fatalf("node %d at view %d after the restart, want E = %d", i, got, E)
		}
		if floor, pending := e.VoteFloor(); floor != E || pending {
			t.Fatalf("node %d floor %d pending %v, want E = %d", i, floor, pending, E)
		}
		if st := loadState(t, f.dbs[i]); st.View != E || st.VoteFloor != E {
			t.Fatalf("node %d record view %d floor %d, want %d / %d", i, st.View, st.VoteFloor, E, E)
		}
	}
	// No certificate enters E, so no member answers a view request until it
	// holds TC(E).
	for i, e := range f.engines {
		if _, err := e.BuildViewReport(types.Hash{1}); !errors.Is(err, ErrViewReportWithheld) {
			t.Fatalf("node %d view report at E without TC(E): %v, want ErrViewReportWithheld", i, err)
		}
	}
	commit, steps, ok := f.feWalk(feAll(n), 0, F, 20)
	if !ok {
		t.Fatalf("no commit at or above F = %d after %d steps; views:%s", F, steps, feViews(f))
	}
	for i, e := range f.engines {
		if _, err := e.BuildViewReport(types.Hash{2}); err != nil {
			t.Fatalf("node %d view report after TC(E): %v", i, err)
		}
	}
	vat := rule.VAT(E)
	if commit != vat {
		t.Fatalf("first commit at or above F at view %d, want VAT(E) = %d", commit, vat)
	}
	if got := f.tcsIn(0, commit); got != 1 || !f.tcViews[E] {
		t.Fatalf("TCs before the first commit: %d (%v), want exactly TC(E = %d)", got, f.tcViews, E)
	}
	for i := 0; i < n; i++ {
		if bad := f.signedBelow(i, E); len(bad) > 0 {
			t.Fatalf("node %d signed or produced below E = %d (F %d): %v", i, E, F, bad)
		}
		f.assertNoProductionBelow(i, E)
	}
	// Point (3): the first proposal after the entry is in VAT(E), its
	// leader entered on TC(E) (the NewView carries it), and it extends
	// the highest QC the TC carries: the lock from the committed chain.
	nv, prop := f.newViews[vat], f.proposals[vat]
	if nv == nil || nv.TimeoutCert.View != E {
		t.Fatalf("NewView of VAT(E) = %d: %+v, want one carrying TC(E)", vat, nv)
	}
	if prop == nil {
		t.Fatalf("no proposal in VAT(E) = %d", vat)
	}
	if prop.JustifyQC.View != nv.TimeoutCert.HighQC.View || prop.JustifyQC.BlockHash != nv.TimeoutCert.HighQC.BlockHash {
		t.Fatalf("proposal justify QC(%d) is not TC(E)'s HighQC(%d)", prop.JustifyQC.View, nv.TimeoutCert.HighQC.View)
	}
	if hq := nv.TimeoutCert.HighQC.View; hq == 0 || hq > before {
		t.Fatalf("TC(E) HighQC view %d, want the pre-restart lock (<= %d)", hq, before)
	}
	for v := range f.proposals {
		if v < vat {
			t.Fatalf("a proposal in view %d < VAT(E)", v)
		}
	}
	// The record after the walk, read by the pin's own decoder: the view
	// past the commit, the floor E, the lock and committed QC from the
	// walk, the entry TC.
	var raw []byte
	if err := f.dbs[0].View(context.Background(), func(tx kv.Tx) error {
		v, err := tx.GetOne(modules.HotStuffState, hotstuffStateKey)
		raw = append([]byte(nil), v...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pin := pinDecode(t, raw)
	if pin.View <= commit || pin.VoteFloor != E || pin.LockedQC.View < commit || pin.LastCommittedQC.View < commit-1 {
		t.Fatalf("pin decoder after the walk: view %d floor %d lock %d committed %d (commit %d, E %d)",
			pin.View, pin.VoteFloor, pin.LockedQC.View, pin.LastCommittedQC.View, commit, E)
	}
	t.Logf("direct: fleet at view %d before the restart, F = %d, E = %d, first commit at view %d = VAT(E), views walked %d, TCs %d",
		before, F, E, commit, uint64(commit-before), f.tcsIn(0, commit))
}

// feExpectedWalk is the TC walk with the switch off: from view start every
// view at or below the floor F times out, each TC enters VAT of its view,
// and the first view above F commits. It returns that view and the TCs.
func feExpectedWalk(rule EnterRule, start, F ViewNumber) (ViewNumber, int) {
	v, tcs := start, 0
	for v <= F {
		v = rule.VAT(v)
		tcs++
	}
	return v, tcs
}

// TestFloorEntryFleetSwitchOff: the same restart with the switch off keeps
// today's behaviour: the members stay in their view, sign Timeouts (and the
// next leaders NewViews) below F,
// and climb one tenure window (or to an epoch boundary) per TC until the
// first view above F commits.
func TestFloorEntryFleetSwitchOff(t *testing.T) {
	const n = 7
	var F ViewNumber
	f, before := feWarm(t, n, func(before ViewNumber) ([]*uint64, []FloorEntryMode) {
		F = ViewNumber(feFloorAbove(before, 1000))
		return feSame(n, uint64(F), FloorEntryOff)
	})
	start := f.engines[0].CurrentView()
	for i, e := range f.engines {
		if e.CurrentView() != start || start >= F {
			t.Fatalf("node %d at view %d after the restart with the switch off (node 0 at %d, F %d)", i, e.CurrentView(), start, F)
		}
	}
	wantCommit, wantTCs := feExpectedWalk(f.engines[0].EnterRule(), start, F)
	commit, steps, ok := f.feWalk(feAll(n), 0, F, 4*wantTCs+20)
	if !ok {
		t.Fatalf("no commit at or above F = %d after %d steps; views:%s", F, steps, feViews(f))
	}
	if got := f.tcsIn(start, commit); commit != wantCommit || got != wantTCs {
		t.Fatalf("walk: first commit at %d with %d TCs, want %d with %d", commit, got, wantCommit, wantTCs)
	}
	if len(f.signedBelow(0, F)) == 0 {
		t.Fatal("switch off: node 0 signed no Timeout below F")
	}
	for _, s := range f.signed[0] {
		if s.view <= F && s.kind != "timeout" && s.kind != "newview" {
			t.Fatalf("switch off: node 0 signed %s at view %d <= F = %d", s.kind, s.view, F)
		}
	}
	t.Logf("off: fleet at view %d, F = %d, first commit at view %d, views walked %d, TCs %d",
		start, F, commit, uint64(commit-start), f.tcsIn(start, commit))
	_ = before
}

// TestFloorEntryFleetFixedBase: the fallback changes only the timer, so the
// walk is the switch-off walk, TC for TC (its time is TCs x base).
func TestFloorEntryFleetFixedBase(t *testing.T) {
	const n = 7
	var F ViewNumber
	f, _ := feWarm(t, n, func(before ViewNumber) ([]*uint64, []FloorEntryMode) {
		F = ViewNumber(feFloorAbove(before, 1000))
		return feSame(n, uint64(F), FloorEntryFixedBase)
	})
	start := f.engines[0].CurrentView()
	wantCommit, wantTCs := feExpectedWalk(f.engines[0].EnterRule(), start, F)
	commit, steps, ok := f.feWalk(feAll(n), 0, F, 4*wantTCs+20)
	if !ok || commit != wantCommit || f.tcsIn(start, commit) != wantTCs {
		t.Fatalf("fixed-base walk: commit %d ok %v TCs %d after %d steps, want %d with %d TCs",
			commit, ok, f.tcsIn(start, commit), steps, wantCommit, wantTCs)
	}
	if c := f.engines[0].ConsecutiveTimeouts(); c != 0 {
		t.Fatalf("c = %d after the commit, want 0", c)
	}
	t.Logf("fixed-base: fleet at view %d, F = %d, first commit at view %d, TCs %d", start, F, commit, wantTCs)
}

// TestFloorEntryFleetRestartKeepsEntry: a member restarted after the entry,
// before TC(E), and once more after the first commit, without the knob and
// with the switch off, comes back at view >= E with floor >= E: the
// entered view and the floor are in the record.
func TestFloorEntryFleetRestartKeepsEntry(t *testing.T) {
	const n = 7
	var F ViewNumber
	f, _ := feWarm(t, n, func(before ViewNumber) ([]*uint64, []FloorEntryMode) {
		F = ViewNumber(feFloorAbove(before, 1000))
		return feSame(n, uint64(F), FloorEntryDirect)
	})
	E := f.engines[0].EnterRule().FloorEntryView(F)
	// Restart 3 right after the entry (nothing signed yet).
	if err := f.start(3, nil, FloorEntryOff); err != nil {
		t.Fatal(err)
	}
	f.reimport(3)
	if v, floor := f.engines[3].CurrentView(), feFloor(f.engines[3]); v < E || floor < E {
		t.Fatalf("restart after the entry: view %d floor %d, want >= %d", v, floor, E)
	}
	// Timeout at E, then restart 3 again before the TC reaches anyone.
	if err := timeoutNow(f.engines[3]); err != nil {
		t.Fatal(err)
	}
	drainOutputs(f.chans[3])
	if err := f.start(3, nil, FloorEntryOff); err != nil {
		t.Fatal(err)
	}
	f.reimport(3)
	if v := f.engines[3].CurrentView(); v != E {
		t.Fatalf("restart after Timeout(E): view %d, want E = %d", v, E)
	}
	if !f.engines[3].roundState.TimedOutInView(E) {
		t.Fatal("restart after Timeout(E) lost the E7a record")
	}
	commit, _, ok := f.feWalk(feAll(n), 3, F, 20)
	if !ok {
		t.Fatalf("no commit >= F after the restarts;%s", feViews(f))
	}
	if err := f.start(3, nil, FloorEntryOff); err != nil {
		t.Fatal(err)
	}
	if v := f.engines[3].CurrentView(); v <= commit {
		t.Fatalf("restart after the commit at %d: view %d", commit, v)
	}
	if bad := f.signedBelow(3, F); len(bad) > 0 {
		t.Fatalf("node 3 signed below F: %v", bad)
	}
}

// R3: the runbook's stall and recovery. Four members enter E with the
// switch on; three restart with the same F and the switch off (they
// journal F and walk from the old view). No TC forms anywhere: four at E
// are short of 2f + 1 = 5, and the three low members' Timeouts at E's
// side are outside their 50-view window. The low members cannot re-enter
// with the same F (one-shot). Recovery: all seven restart with the switch
// on and F' = F + 200 (8 divides 200, so E' = E + 200 and E' - E is
// exactly the minimum gap). They enter E', form TC(E') and commit at
// VAT(E'), and nothing is signed below E' after the second restart.
func TestFloorEntryFleetStallRecovery(t *testing.T) {
	const n = 7
	var F ViewNumber
	f, _ := feWarm(t, n, func(before ViewNumber) ([]*uint64, []FloorEntryMode) {
		F = ViewNumber(feFloorAbove(before, 1000))
		floors, modes := feSame(n, uint64(F), FloorEntryDirect)
		for i := 4; i < n; i++ {
			modes[i] = FloorEntryOff
		}
		return floors, modes
	})
	rule := f.engines[0].EnterRule()
	E := rule.FloorEntryView(F)
	for i := 0; i < n; i++ {
		v := f.engines[i].CurrentView()
		if (i < 4) != (v == E) {
			t.Fatalf("node %d at view %d after the first restart (E = %d)", i, v, E)
		}
	}
	// The stall: everyone keeps timing out, nothing forms.
	tcs := len(f.tcViews)
	for k := 0; k < 12; k++ {
		f.stepLive(feAll(n))
	}
	for i := 0; i < n; i++ {
		if c, ok := f.committedAtOrAbove(i, F); ok {
			t.Fatalf("node %d committed at %d during the stall", i, c)
		}
	}
	for v := range f.tcViews {
		if v >= F {
			t.Fatalf("TC(%d) formed during the stall", v)
		}
	}
	t.Logf("stall: 12 steps, TCs before %d after %d (all below F = %d); views:%s", tcs, len(f.tcViews), F, feViews(f))
	// A low member cannot re-enter with the same F: one-shot.
	same := uint64(F)
	if err := f.start(4, &same, FloorEntryDirect); !errors.Is(err, ErrFloorEntryRepeat) {
		t.Fatalf("low member re-entry with the same F: %v, want ErrFloorEntryRepeat", err)
	}
	// Recovery: all seven with F' = F + 200.
	F2 := F + 200
	E2 := rule.FloorEntryView(F2)
	if E2 != E+200 {
		t.Fatalf("E' = %d, want E + 200 = %d", E2, E+200)
	}
	f.pump()
	f.resetSigned()
	for i := 0; i < n; i++ {
		v := uint64(F2)
		if err := f.start(i, &v, FloorEntryDirect); err != nil {
			t.Fatalf("node %d recovery start (F' %d): %v", i, F2, err)
		}
	}
	for i := 0; i < n; i++ {
		f.reimport(i)
		if v := f.engines[i].CurrentView(); v != E2 {
			t.Fatalf("node %d at view %d after the recovery start, want E' = %d", i, v, E2)
		}
	}
	commit, steps, ok := f.feWalk(feAll(n), 0, F2, 20)
	if !ok {
		t.Fatalf("no commit at or above F' = %d after %d steps; views:%s", F2, steps, feViews(f))
	}
	if vat := rule.VAT(E2); commit != vat || !f.tcViews[E2] {
		t.Fatalf("first commit at %d (TC(E') %v), want VAT(E') = %d after TC(E')", commit, f.tcViews[E2], vat)
	}
	for i := 0; i < n; i++ {
		if bad := f.signedBelow(i, E2); len(bad) > 0 {
			t.Fatalf("node %d signed below E' = %d after the recovery start: %v", i, E2, bad)
		}
		f.assertNoProductionBelow(i, E2)
	}
	t.Logf("recovery: F = %d, E = %d, F' = %d, E' = %d, first commit at %d = VAT(E')", F, E, F2, E2, commit)
}

func feFloor(e *ConsensusEngine) ViewNumber {
	floor, _ := e.VoteFloor()
	return floor
}

// TestFloorEntryFleetLowerFloorConverges: one member restarts with a floor
// 400 views below the others' (switch on, and in a second run switch off).
// It sits at its own floor; the six others form TC(E); the NewView of
// VAT(E) (no distance bound, AM48 1.3) moves it there, it votes, and it
// commits the fleet's block at VAT(E).
func TestFloorEntryFleetLowerFloorConverges(t *testing.T) {
	for _, low := range []FloorEntryMode{FloorEntryDirect, FloorEntryOff} {
		t.Run(low.String(), func(t *testing.T) {
			const n = 7
			var F, FLow ViewNumber
			f, _ := feWarm(t, n, func(before ViewNumber) ([]*uint64, []FloorEntryMode) {
				F = ViewNumber(feFloorAbove(before, 1000))
				FLow = F - 400
				floors, modes := feSame(n, uint64(F), FloorEntryDirect)
				fl := uint64(FLow)
				floors[6], modes[6] = &fl, low
				return floors, modes
			})
			E := f.engines[0].EnterRule().FloorEntryView(F)
			if v := f.engines[6].CurrentView(); v >= E {
				t.Fatalf("low member already at %d", v)
			}
			commit, _, ok := f.feWalk(feAll(n), 6, F, 20)
			if !ok {
				t.Fatalf("low member did not commit >= F = %d;%s", F, feViews(f))
			}
			if c0, _ := f.committedAtOrAbove(0, F); c0 != commit {
				t.Fatalf("low member committed at %d, node 0 at %d", commit, c0)
			}
			voted := false
			for _, s := range f.signed[6] {
				voted = voted || (s.kind == "vote" && s.view == f.engines[0].EnterRule().VAT(E))
			}
			if !voted {
				t.Fatalf("low member never voted at VAT(E); signed %v", f.signed[6])
			}
			if bad := f.signedBelow(0, F); len(bad) > 0 {
				t.Fatalf("node 0 signed below F: %v", bad)
			}
			t.Logf("low member (%v, floor %d) at view %d after TC(%d), commit %d", low, FLow, f.engines[6].CurrentView(), E, commit)
		})
	}
}

// TestFloorEntryFleetOneMemberFarAhead: a floor mistyped on one member
// (F + 24). The six others enter F and keep committing without it; it
// signs nothing below its own entry view, and rejoins (votes) once the
// fleet's views pass its floor. Recovery path: none needed beyond waiting
// for the fleet, as long as the others hold a quorum.
func TestFloorEntryFleetOneMemberFarAhead(t *testing.T) {
	const n = 7
	var F, FHi ViewNumber
	f, _ := feWarm(t, n, func(before ViewNumber) ([]*uint64, []FloorEntryMode) {
		F = ViewNumber(feFloorAbove(before, 1000))
		FHi = F + 24
		floors, modes := feSame(n, uint64(F), FloorEntryDirect)
		hi := uint64(FHi)
		floors[6] = &hi
		return floors, modes
	})
	if v := f.engines[6].CurrentView(); v != FHi {
		t.Fatalf("far member at %d, want %d", v, FHi)
	}
	others := feAll(n)[:6]
	// The fleet commits past FHi without member 6 timing out (its timer is
	// not fired: it is "lost" until the fleet arrives).
	if _, _, ok := f.feWalk(others, 0, FHi+1, 200); !ok {
		t.Fatalf("the six did not commit above FHi = %d;%s", FHi, feViews(f))
	}
	if bad := f.signedBelow(6, FHi); len(bad) > 0 {
		t.Fatalf("far member signed below its floor: %v", bad)
	}
	if _, _, ok := f.feWalk(feAll(n), 6, FHi+1, 40); !ok {
		t.Fatalf("far member never committed after the fleet arrived;%s", feViews(f))
	}
	voted := 0
	for _, s := range f.signed[6] {
		if s.kind == "vote" {
			voted++
		}
	}
	if voted == 0 {
		t.Fatal("far member never voted after the fleet arrived")
	}
}

// S2: seven validators on real libp2p hosts, each started through
// Service.Start (vote store, recoverState with the operator floor, seed,
// journal, pacemaker, announce) with the switch on and F about 1,000
// views above genesis. Every member enters E at recovery, the fleet times
// out once there and commits above F within seconds; a walk of ~1,000 TCs
// at the 1.5 s base would not finish in the test's window.
func TestFloorEntryFleetServiceStartRealLibp2p(t *testing.T) {
	alSkipShort(t)
	const F = ViewNumber(1000)
	f := newAlFleet(t, 7, nil, nil, true)
	type entry struct{ floor, e, from ViewNumber }
	var (
		mu      sync.Mutex
		entries []entry
	)
	orig := logFloorEntry
	logFloorEntry = func(mode FloorEntryMode, floor, e, from, lock, committed ViewNumber) {
		mu.Lock()
		entries = append(entries, entry{floor, e, from})
		mu.Unlock()
		orig(mode, floor, e, from, lock, committed)
	}
	t.Cleanup(func() { logFloorEntry = orig })
	for _, s := range f.svcs {
		// The record a copy of the source datadir carries (view 1).
		saveState(t, s.db, &ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
		floor := uint64(F)
		if err := s.SetOperatorVoteFloor(floor); err != nil {
			t.Fatal(err)
		}
		s.SetFloorEntryMode(FloorEntryDirect)
	}
	f.connect(t, nil)
	E := f.svcs[0].engine.Engine().EnterRule().FloorEntryView(F)
	for i, s := range f.svcs {
		if err := s.Start(); err != nil {
			t.Fatalf("Start %d: %v", i, err)
		}
		t.Cleanup(s.Stop)
		// The jump itself: right after Start the member is at E, with one
		// entry logged per member so far (a walk would log nothing).
		if v := s.engine.Engine().CurrentView(); v < E {
			t.Fatalf("validator %d at view %d right after Start, want E = %d", i, v, E)
		}
		mu.Lock()
		n := len(entries)
		last := entries[n-1:]
		mu.Unlock()
		if n != i+1 || last[0] != (entry{F, E, 1}) {
			t.Fatalf("after starting validator %d: entry log %v, want %d lines, the last F %d E %d from 1", i, last, i+1, F, E)
		}
	}
	time.Sleep(2 * time.Second) // as alFleet.start: subscriptions propagate
	commits := f.run(10 * time.Second)
	for i, s := range f.svcs {
		e := s.engine.Engine()
		if c := e.LastCommittedQC().View; c < F {
			t.Fatalf("validator %d committed QC at view %d, want >= F = %d (commits %v)", i, c, F, commits)
		}
		if floor, _ := e.VoteFloor(); floor < E {
			t.Fatalf("validator %d floor %d, want >= E = %d", i, floor, E)
		}
	}
	f.chain.sameCommits(t, []int{0, 1, 2, 3, 4, 5, 6})
	t.Logf("7 validators through Service.Start, F = %d, E = %d: commits per node %v, views %v", F, E, commits, func() []ViewNumber {
		var v []ViewNumber
		for _, s := range f.svcs {
			v = append(v, s.engine.Engine().CurrentView())
		}
		return v
	}())
}

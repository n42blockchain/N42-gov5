// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM46 slot-anchored view timer, as amended by AM46a, on the pacemaker and
// the engine, driven by the pinned AM46 vectors file
// (params/testdata/profile1/AM46). The node implements AM46a: the anchored
// arms are checked against the am46a values; AM46's deadlineMs is the upper
// bound (P1) only.

package hotstuff

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// am46VectorsSHA256 is params.AM46VectorsSHA256 (a test constant there).
const am46VectorsSHA256 = "a5c49ed582b0d98cefdd5c11a679050bc3894e17d30556b9d9fd2e9e7a64d8ad"

type am46Vectors struct {
	Constants struct {
		GenesisTime     uint64 `json:"genesisTime"`
		N               int    `json:"n"`
		G               uint32 `json:"g"`
		EffectiveBaseMs uint64 `json:"effectiveBaseMs"`
		EffectiveMaxMs  uint64 `json:"effectiveMaxMs"`
	} `json:"constants"`
	AnchorRows []struct {
		Row             int    `json:"row"`
		Name            string `json:"name"`
		BlockIntervalMs uint64 `json:"blockIntervalMs"`
		ParentTime      uint64 `json:"parentTime"`
		EntryMs         uint64 `json:"entryMs"`
		C               uint32 `json:"c"`
		AnchorMs        uint64 `json:"anchorMs"`
		TimeoutMs       uint64 `json:"timeoutMs"`
		DeadlineMs      uint64 `json:"deadlineMs"`
		AM46aMarginMs   uint64 `json:"am46aMarginMs"`
		AM46aDeadlineMs uint64 `json:"am46aDeadlineMs"`
		AM46aTerm       string `json:"am46aTerm"`
	} `json:"anchorRows"`
	Restart []struct {
		BlockIntervalMs uint64 `json:"blockIntervalMs"`
		ParentTime      uint64 `json:"parentTime"`
		RestartMs       uint64 `json:"restartMs"`
		C               uint32 `json:"c"`
		AnchorMs        uint64 `json:"anchorMs"`
		DeadlineMs      uint64 `json:"deadlineMs"`
	} `json:"restart"`
	UnanchoredArms []struct {
		Arm               string `json:"arm"`
		C                 uint32 `json:"c"`
		BlockIntervalMs   uint64 `json:"blockIntervalMs"`
		ParentTime        uint64 `json:"parentTime"`
		NowMs             uint64 `json:"nowMs"`
		DeadlineMs        uint64 `json:"deadlineMs"`
		AnchoredWouldBeMs uint64 `json:"anchoredWouldBeMs"`
	} `json:"unanchoredArms"`
	AM46a struct {
		Rows    []am46aRow     `json:"rows"`
		Restart []am46aRestart `json:"restart"`
	} `json:"am46a"`
}

// am46aRow is a row of the vectors' am46a section: a view entered by QC or
// TC on its own timers.
type am46aRow struct {
	Shape           string `json:"shape"`
	Entry           string `json:"entry"`
	BlockIntervalMs uint64 `json:"blockIntervalMs"`
	BaseTimeoutMs   uint64 `json:"baseTimeoutMs"`
	MaxTimeoutMs    uint64 `json:"maxTimeoutMs"`
	N               int    `json:"n"`
	G               uint32 `json:"g"`
	ParentTime      uint64 `json:"parentTime"`
	EntryMs         uint64 `json:"entryMs"`
	C               uint32 `json:"c"`
	AnchorMs        uint64 `json:"anchorMs"`
	TimeoutMs       uint64 `json:"timeoutMs"`
	MarginMs        uint64 `json:"marginMs"`
	DeadlineMs      uint64 `json:"deadlineMs"`
	Term            string `json:"term"`
	AM46DeadlineMs  uint64 `json:"am46DeadlineMs"`
}

// am46aRestart is a restart row of the vectors' am46a section.
type am46aRestart struct {
	Shape           string `json:"shape"`
	Entry           string `json:"entry"`
	BlockIntervalMs uint64 `json:"blockIntervalMs"`
	BaseTimeoutMs   uint64 `json:"baseTimeoutMs"`
	ParentTime      uint64 `json:"parentTime"`
	RestartMs       uint64 `json:"restartMs"`
	AnchorMs        uint64 `json:"anchorMs"`
	MarginMs        uint64 `json:"marginMs"`
	DeadlineMs      uint64 `json:"deadlineMs"`
	AM46DeadlineMs  uint64 `json:"am46DeadlineMs"`
}

func loadAM46(t *testing.T) *am46Vectors {
	t.Helper()
	raw, err := os.ReadFile("../../../params/testdata/profile1/AM46/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != am46VectorsSHA256 {
		t.Fatalf("AM46 vectors sha256 %s, want %s", got, am46VectorsSHA256)
	}
	var v am46Vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.AnchorRows) != 17 || len(v.Restart) != 4 || len(v.UnanchoredArms) != 6 ||
		len(v.AM46a.Rows) != 75 || len(v.AM46a.Restart) != 15 {
		t.Fatalf("unexpected AM46 vectors: %d anchor rows, %d restart, %d unanchored, %d am46a rows, %d am46a restart",
			len(v.AnchorRows), len(v.Restart), len(v.UnanchoredArms), len(v.AM46a.Rows), len(v.AM46a.Restart))
	}
	for _, r := range v.AnchorRows {
		if r.AM46aTerm == "" {
			t.Fatalf("anchor row %d %s has no AM46a values", r.Row, r.Name)
		}
	}
	return &v
}

// am46LockQC is the lock of the am46Engine: a QC of view 0 naming a block
// whose header the engine's lookup holds.
func am46LockQC() QuorumCertificate {
	return QuorumCertificate{View: 0, BlockHash: types.Hash{0x46}}
}

// am46Engine is a profile-1 engine (fixed genesis set, H2-v4) with the
// AM46 constants' effective timer, its anchor clock at *now and the header
// of the lock's block stamped *parent (0: not held).
func am46Engine(t *testing.T, v *am46Vectors, intervalMs uint64, now *time.Time, parent *uint64) (*ConsensusEngine, *testSetup) {
	t.Helper()
	return am46EngineTimers(t, v.Constants.GenesisTime, v.Constants.N, v.Constants.EffectiveBaseMs, v.Constants.EffectiveMaxMs, intervalMs, now, parent)
}

// am46EngineTimers is am46Engine on a committee of n with the effective
// timers (baseMs, maxMs) and genesis time g.
func am46EngineTimers(t *testing.T, g uint64, n int, baseMs, maxMs, intervalMs uint64, now *time.Time, parent *uint64) (*ConsensusEngine, *testSetup) {
	t.Helper()
	setup := newTestSetup(t, n)
	em := NewEpochManager(setup.vs)
	em.SetFixedSet()
	e := NewConsensusEngineWithEpochManager(0, setup.keys[0], em, baseMs, maxMs, make(chan EngineOutput, 1024))
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	// The lock certifies a block the parent-time lookup knows (the genesis
	// QC names the zero hash, which is never looked up).
	e.mu.Lock()
	e.roundState.lockedQC = am46LockQC()
	e.mu.Unlock()
	lock := am46LockQC().BlockHash
	e.SetProfile1ViewTimer(g, intervalMs, func(h types.Hash) (uint64, bool) {
		if h != lock || *parent == 0 {
			return 0, false
		}
		return *parent, true
	})
	if e.p1Timer != nil {
		e.p1Timer.now = func() time.Time { return *now }
	}
	return e, setup
}

// TestProfile1AM46AnchorRowsPacemaker: every anchor row armed on the
// pacemaker with the AM46 timer for n = 4 gives the AM46a margin, deadline
// max(entry + timeout(c), anchor + m(c)) and term, never later than AM46's
// anchor + timeout(c).
func TestProfile1AM46AnchorRowsPacemaker(t *testing.T) {
	v := loadAM46(t)
	if g := BackoffGroupSize(v.Constants.N); g != v.Constants.G {
		t.Fatalf("g = %d, want %d", g, v.Constants.G)
	}
	checked := 0
	for _, r := range v.AnchorRows {
		anchor := params.Profile1ViewAnchorMs(v.Constants.GenesisTime, r.BlockIntervalMs, r.ParentTime, r.EntryMs)
		if anchor != r.AnchorMs {
			t.Errorf("row %d %s: anchor %d, want %d", r.Row, r.Name, anchor, r.AnchorMs)
		}
		p := NewPacemaker(v.Constants.EffectiveBaseMs, v.Constants.EffectiveMaxMs)
		p.SetCommitteeSize(v.Constants.N)
		p.SetFixedBase(true)
		if got := uint64(p.TimeoutDuration(r.C).Milliseconds()); got != r.TimeoutMs {
			t.Errorf("row %d %s: timeout(%d) %d, want %d", r.Row, r.Name, r.C, got, r.TimeoutMs)
		}
		rearm := p.RearmChan()
		arm := p.ResetForViewAnchored(1, r.C, time.UnixMilli(int64(r.EntryMs)), anchor, r.BlockIntervalMs)
		got := uint64(p.Deadline().UnixMilli())
		if got != r.AM46aDeadlineMs || arm.deadlineMs != r.AM46aDeadlineMs || arm.marginMs != r.AM46aMarginMs || arm.term != r.AM46aTerm {
			t.Errorf("row %d %s: deadline %d (arm %+v), want %d, m %d, %s", r.Row, r.Name, got, arm,
				r.AM46aDeadlineMs, r.AM46aMarginMs, r.AM46aTerm)
		}
		if got > r.DeadlineMs || got < r.EntryMs+r.TimeoutMs {
			t.Errorf("row %d %s: deadline %d outside [entry + T %d, AM46 %d]", r.Row, r.Name, got, r.EntryMs+r.TimeoutMs, r.DeadlineMs)
		}
		select {
		case <-rearm:
		default:
			t.Errorf("row %d %s: ResetForViewAnchored sent no rearm signal", r.Row, r.Name)
		}
		checked++
	}
	if checked != 17 {
		t.Fatalf("checked %d anchor rows, want 17", checked)
	}
}

// TestProfile1AM46ViewEntryByQCIsAnchored: entering view v by QC
// (advanceToView) arms the AM46a deadline on the engine, for every anchor
// row with I > 0 (P = 0 is the row whose header is not held).
func TestProfile1AM46ViewEntryByQCIsAnchored(t *testing.T) {
	v := loadAM46(t)
	checked := 0
	for _, r := range v.AnchorRows {
		if r.BlockIntervalMs == 0 {
			continue // I = 0: no anchor, checked on the pacemaker
		}
		now, parent := time.UnixMilli(int64(r.EntryMs)), r.ParentTime
		e, _ := am46Engine(t, v, r.BlockIntervalMs, &now, &parent)
		e.mu.Lock()
		e.roundState.consecutiveTimeouts = r.C
		next := e.roundState.CurrentView() + 1
		err := e.advanceToView(next)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if got := uint64(e.Pacemaker().Deadline().UnixMilli()); got != r.AM46aDeadlineMs {
			t.Errorf("row %d %s: view-entry deadline %d, want %d (%s; anchor %d, m %d, T %d)",
				r.Row, r.Name, got, r.AM46aDeadlineMs, r.AM46aTerm, r.AnchorMs, r.AM46aMarginMs, r.TimeoutMs)
		}
		checked++
	}
	if checked < 16 {
		t.Fatalf("checked %d anchor rows with I > 0, want at least 16", checked)
	}
}

// am46aCheckRealClock checks a deadline armed from the real clock at
// now + d (an I = 0 arm: the anchor is the entry, the margin 0).
func am46aCheckRealClock(t *testing.T, what string, e *ConsensusEngine, before time.Time, d time.Duration) {
	t.Helper()
	got := e.Pacemaker().Deadline()
	if got.Before(before.Add(d)) || got.After(time.Now().Add(d)) {
		t.Errorf("%s: deadline %v not now + %v armed in [%v, now]", what, got, d, before)
	}
}

// TestProfile1AM46aRowsPacemaker: every row of the am46a section on the
// pacemaker with the row's own timers and committee (n = 7, g = 3).
func TestProfile1AM46aRowsPacemaker(t *testing.T) {
	v := loadAM46(t)
	checked := 0
	for i, r := range v.AM46a.Rows {
		name := r.Shape + "/" + r.Entry
		if g := BackoffGroupSize(r.N); g != r.G {
			t.Fatalf("am46a row %d %s: g = %d, want %d", i, name, g, r.G)
		}
		baseEff, maxEff := params.Profile1EffectiveTimeoutsMs(r.BaseTimeoutMs, r.MaxTimeoutMs, r.BlockIntervalMs)
		anchor := params.Profile1ViewAnchorMs(v.Constants.GenesisTime, r.BlockIntervalMs, r.ParentTime, r.EntryMs)
		if anchor != r.AnchorMs {
			t.Errorf("am46a row %d %s c=%d: anchor %d, want %d", i, name, r.C, anchor, r.AnchorMs)
		}
		p := NewPacemaker(baseEff, maxEff)
		p.SetCommitteeSize(r.N)
		p.SetFixedBase(true)
		if got := uint64(p.TimeoutDuration(r.C).Milliseconds()); got != r.TimeoutMs {
			t.Errorf("am46a row %d %s: timeout(%d) %d, want %d", i, name, r.C, got, r.TimeoutMs)
		}
		arm := p.ResetForViewAnchored(1, r.C, time.UnixMilli(int64(r.EntryMs)), anchor, r.BlockIntervalMs)
		got := uint64(p.Deadline().UnixMilli())
		if got != r.DeadlineMs || arm.deadlineMs != r.DeadlineMs || arm.marginMs != r.MarginMs || arm.term != r.Term {
			t.Errorf("am46a row %d %s c=%d: deadline %d (arm %+v), want %d, m %d, %s", i, name, r.C, got, arm,
				r.DeadlineMs, r.MarginMs, r.Term)
		}
		if got > r.AM46DeadlineMs {
			t.Errorf("am46a row %d %s c=%d: deadline %d later than AM46's %d", i, name, r.C, got, r.AM46DeadlineMs)
		}
		checked++
	}
	if checked != 75 {
		t.Fatalf("checked %d am46a rows, want 75", checked)
	}
}

// TestProfile1AM46aRowsViewEntry: every row of the am46a section entered
// by QC on the engine (advanceToView) with the row's timers, committee and
// c. I = 0 wires no anchor: the arm is the real clock's now + timeout(c),
// which the row's deadline (entry + timeout(c), margin 0) states.
func TestProfile1AM46aRowsViewEntry(t *testing.T) {
	v := loadAM46(t)
	checked := 0
	for i, r := range v.AM46a.Rows {
		name := r.Shape + "/" + r.Entry
		baseEff, maxEff := params.Profile1EffectiveTimeoutsMs(r.BaseTimeoutMs, r.MaxTimeoutMs, r.BlockIntervalMs)
		now, parent := time.UnixMilli(int64(r.EntryMs)), r.ParentTime
		e, _ := am46EngineTimers(t, v.Constants.GenesisTime, r.N, baseEff, maxEff, r.BlockIntervalMs, &now, &parent)
		e.mu.Lock()
		e.roundState.consecutiveTimeouts = r.C
		before := time.Now()
		err := e.advanceToView(e.roundState.CurrentView() + 1)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if r.BlockIntervalMs == 0 {
			if r.MarginMs != 0 || r.DeadlineMs != r.EntryMs+r.TimeoutMs {
				t.Fatalf("am46a row %d %s: I = 0 row is not entry + timeout(c)", i, name)
			}
			am46aCheckRealClock(t, name, e, before, time.Duration(r.TimeoutMs)*time.Millisecond)
		} else if got := uint64(e.Pacemaker().Deadline().UnixMilli()); got != r.DeadlineMs {
			t.Errorf("am46a row %d %s c=%d: view-entry deadline %d, want %d (%s)", i, name, r.C, got, r.DeadlineMs, r.Term)
		}
		checked++
	}
	if checked != 75 {
		t.Fatalf("checked %d am46a rows, want 75", checked)
	}
}

// TestProfile1AM46aRestartRows: RestoreState arms max(now + base_eff,
// anchor + m(0)) with entry = the restart time, for the 15 am46a restart
// rows, whatever c is restored (c = 4 here, deep in back-off for g = 3).
func TestProfile1AM46aRestartRows(t *testing.T) {
	v := loadAM46(t)
	checked := 0
	for i, r := range v.AM46a.Restart {
		name := r.Shape + "/" + r.Entry
		baseEff, maxEff := params.Profile1EffectiveTimeoutsMs(r.BaseTimeoutMs, 0, r.BlockIntervalMs)
		now, parent := time.UnixMilli(int64(r.RestartMs)), r.ParentTime
		e, _ := am46EngineTimers(t, v.Constants.GenesisTime, 7, baseEff, maxEff, r.BlockIntervalMs, &now, &parent)
		before := time.Now()
		e.RestoreState(10, am46LockQC(), GenesisQC(), 4)
		if r.BlockIntervalMs == 0 {
			if r.MarginMs != 0 || r.DeadlineMs != r.RestartMs+baseEff {
				t.Fatalf("am46a restart %d %s: I = 0 row is not now + base_eff", i, name)
			}
			am46aCheckRealClock(t, name, e, before, time.Duration(baseEff)*time.Millisecond)
		} else if got := uint64(e.Pacemaker().Deadline().UnixMilli()); got != r.DeadlineMs {
			t.Errorf("am46a restart %d %s: deadline %d, want %d (anchor %d, m %d)", i, name, got, r.DeadlineMs, r.AnchorMs, r.MarginMs)
		}
		if e.roundState.ConsecutiveTimeouts() != 4 {
			t.Errorf("am46a restart %d %s: c not restored", i, name)
		}
		checked++
	}
	if checked != 15 {
		t.Fatalf("checked %d am46a restart rows, want 15", checked)
	}
}

// am46TimedOutEntry: a view this member already timed out in (a restored
// E7a record) is entered at now + base_eff, unanchored, whatever c is (the
// vector row has c = 4 >= g = 2, where timeout(c) = 24 s), not at the
// anchored deadline anchor + timeout(c).
func am46TimedOutEntry(t *testing.T, v *am46Vectors, intervalMs, parentTime, nowMs uint64, c uint32, anchoredWouldBe uint64) {
	t.Helper()
	if c < v.Constants.G {
		t.Fatalf("timed-out entry row c = %d does not reach back-off (g = %d)", c, v.Constants.G)
	}
	now, parent := time.UnixMilli(int64(nowMs)), parentTime
	e, _ := am46Engine(t, v, intervalMs, &now, &parent)
	e.mu.Lock()
	e.roundState.consecutiveTimeouts = c
	next := e.roundState.CurrentView() + 1
	e.roundState.RecordTimeoutView(next)
	before := time.Now()
	err := e.advanceToView(next)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	am46CheckUnanchored(t, "entry-into-timed-out-view", e, before, anchoredWouldBe)
	// The anchored deadline the row rules out is anchor + timeout(c).
	anchor := params.Profile1ViewAnchorMs(v.Constants.GenesisTime, intervalMs, parentTime, nowMs)
	if want := anchor + uint64(e.Pacemaker().TimeoutDuration(c).Milliseconds()); want != anchoredWouldBe {
		t.Fatalf("anchoredWouldBeMs %d, anchor + timeout(c) = %d", anchoredWouldBe, want)
	}
}

// TestProfile1AM46RestartArm: on the AM46 restart rows (which carry only
// AM46's anchor + base_eff), RestoreState arms AM46a's max(now + base_eff,
// anchor + m(0)) with entry = the restart time, whatever c is restored,
// never later than AM46's deadline.
func TestProfile1AM46RestartArm(t *testing.T) {
	v := loadAM46(t)
	for _, r := range v.Restart {
		if a := params.Profile1ViewAnchorMs(v.Constants.GenesisTime, r.BlockIntervalMs, r.ParentTime, r.RestartMs); a != r.AnchorMs {
			t.Errorf("restart c=%d: anchor %d, want %d", r.C, a, r.AnchorMs)
		}
		base := v.Constants.EffectiveBaseMs
		want := max(r.RestartMs+base, r.AnchorMs+params.Profile1MarginMs(base, r.BlockIntervalMs, base))
		now, parent := time.UnixMilli(int64(r.RestartMs)), r.ParentTime
		e, _ := am46Engine(t, v, r.BlockIntervalMs, &now, &parent)
		e.RestoreState(10, am46LockQC(), GenesisQC(), r.C)
		got := uint64(e.Pacemaker().Deadline().UnixMilli())
		if got != want {
			t.Errorf("restart c=%d: deadline %d, want %d (max(restart + base_eff, anchor %d + m(0)))", r.C, got, want, r.AnchorMs)
		}
		if got > r.DeadlineMs {
			t.Errorf("restart c=%d: deadline %d later than AM46's %d", r.C, got, r.DeadlineMs)
		}
		if e.roundState.ConsecutiveTimeouts() != r.C {
			t.Errorf("restart c=%d: c not restored (%d)", r.C, e.roundState.ConsecutiveTimeouts())
		}
	}
}

// am46CheckUnanchored checks a deadline armed from the real clock at base_eff
// and not at the anchor the engine's clock (the vector's nowMs, years
// before the real clock) would give.
func am46CheckUnanchored(t *testing.T, arm string, e *ConsensusEngine, before time.Time, anchoredWouldBe uint64) {
	t.Helper()
	base := e.Pacemaker().TimeoutDuration(0)
	d := e.Pacemaker().Deadline()
	if d.Before(before.Add(base)) || d.After(time.Now().Add(base)) {
		t.Errorf("%s: deadline %v not now + base_eff (%v) armed in [%v, now]", arm, d, base, before)
	}
	if uint64(d.UnixMilli()) == anchoredWouldBe {
		t.Errorf("%s: deadline is the anchored one", arm)
	}
}

// TestProfile1AM46UnanchoredArms: rearmBase (AM42 item 2), the announce (a)
// re-arm, the return from catch-up (OnCaughtUp), the weak-sync catch-up
// arm after roundState.Timeout() and the entry into a view already timed
// out in stay now + base_eff, also in back-off.
func TestProfile1AM46UnanchoredArms(t *testing.T) {
	v := loadAM46(t)
	for _, r := range v.UnanchoredArms {
		now, parent := time.UnixMilli(int64(r.NowMs)), r.ParentTime
		if r.DeadlineMs != r.NowMs+v.Constants.EffectiveBaseMs {
			t.Fatalf("%s: vector deadline %d is not now + base_eff", r.Arm, r.DeadlineMs)
		}
		switch r.Arm {
		case "rebroadcast-rearmBase":
			e, _ := am46Engine(t, v, r.BlockIntervalMs, &now, &parent)
			before := time.Now()
			e.mu.Lock()
			e.roundState.consecutiveTimeouts = 4
			e.rearmBase(e.roundState.CurrentView())
			e.mu.Unlock()
			am46CheckUnanchored(t, r.Arm, e, before, r.AnchoredWouldBeMs)
		case "announce-a-rearm", "return-from-catch-up":
			e, _ := am46Engine(t, v, r.BlockIntervalMs, &now, &parent)
			e.mu.Lock()
			e.roundState.consecutiveTimeouts = 4
			e.mu.Unlock()
			before := time.Now()
			if err := e.OnCaughtUp(); err != nil {
				t.Fatal(err)
			}
			am46CheckUnanchored(t, r.Arm, e, before, r.AnchoredWouldBeMs)
		case "entry-into-timed-out-view":
			am46TimedOutEntry(t, v, r.BlockIntervalMs, r.ParentTime, r.NowMs, r.C, r.AnchoredWouldBeMs)
		case "catch-up-arm-after-timeout":
			am46CatchUpArm(t, v, r.BlockIntervalMs, now, parent, r.AnchoredWouldBeMs)
		case "entry-by-f+1-timeouts-own-timeout-signed":
			// Driven end to end, with this row's numbers, by
			// TestProfile1AM46JoinSignsUnanchored ("join, vector row, c = 4").
			if r.NowMs != 1700000801500 || r.C != 4 || r.AnchoredWouldBeMs != 1700000832000 {
				t.Fatalf("%s: row changed (%d, c %d, %d); update the join test", r.Arm, r.NowMs, r.C, r.AnchoredWouldBeMs)
			}
		default:
			t.Fatalf("unknown arm %q", r.Arm)
		}
	}
}

// am46CatchUpArm drives the weak-sync catch-up: f + 1 future Timeouts make
// the node join view 5 and time out in it at once. Entered with c = 2
// (timeout(3) = 12 s), the arm is still now + base_eff.
func am46CatchUpArm(t *testing.T, v *am46Vectors, intervalMs uint64, now time.Time, parent uint64, anchoredWouldBe uint64) {
	t.Helper()
	setup := newTestSetup(t, v.Constants.N)
	base, _ := newTestServiceWithDB(t, setup)
	_, e, _, _ := jcJournalLessNode(t, setup, base)
	p := NewPacemaker(v.Constants.EffectiveBaseMs, v.Constants.EffectiveMaxMs)
	p.SetFixedBase(true)
	e.mu.Lock()
	e.pacemaker = p
	e.mu.Unlock()
	e.syncPacemakerCommittee()
	lock := e.LockedQC().BlockHash
	e.SetProfile1ViewTimer(v.Constants.GenesisTime, intervalMs, func(h types.Hash) (uint64, bool) { return parent, h == lock })
	e.p1Timer.now = func() time.Time { return now }
	e.mu.Lock()
	e.roundState.consecutiveTimeouts = 2
	e.mu.Unlock()
	before := time.Now()
	for _, tm := range []*TimeoutMessage{p1FutureTimeout(setup, 1, 5), p1FutureTimeout(setup, 3, 7)} {
		if err := p1Deliver(e, MsgTimeout, tm); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.CurrentView(); got != 5 || !e.roundState.TimedOutInView(5) {
		t.Fatalf("view %d (timed out in 5: %v) after the weak-sync join, want 5", got, e.roundState.TimedOutInView(5))
	}
	if c := e.roundState.ConsecutiveTimeouts(); c != 3 {
		t.Fatalf("c = %d after the catch-up timeout, want 3", c)
	}
	am46CheckUnanchored(t, "catch-up-arm-after-timeout", e, before, anchoredWouldBe)
}

// am46RecordAnchor returns the viewTimerAnchor of a logged start record.
func am46RecordAnchor(rec []interface{}) interface{} {
	for i := 0; i+1 < len(rec); i += 2 {
		if rec[i] == "viewTimerAnchor" {
			return rec[i+1]
		}
	}
	return nil
}

// TestProfile1AM46WireFromService: the service hands the engine G from the
// stored genesis header, I from the chain config, and a header-time lookup
// on its database (P = 0 for a header it does not hold).
func TestProfile1AM46WireFromService(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, h := newTestServiceWithDB(t, setup)
	h.chainConfig = &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{
		BlockIntervalMs: 8000, BaseTimeoutMs: 6000, MaxTimeoutMs: 30000,
	}}
	genesis := &block.Header{Number: uint256.NewInt(0), Difficulty: uint256.NewInt(0), Time: 1700000000}
	child := &block.Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0), Time: 1700000800}
	if err := s.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, genesis)
		rawdb.WriteHeader(tx, child)
		return rawdb.WriteCanonicalHash(tx, genesis.Hash(), 0)
	}); err != nil {
		t.Fatal(err)
	}
	s.wireProfile1ViewTimer()
	e := h.Engine()
	if e.p1Timer == nil || e.p1Timer.genesis != 1700000000 || e.p1Timer.intervalMs != 8000 {
		t.Fatalf("timer not wired: %+v", e.p1Timer)
	}
	if a := am46RecordAnchor(s.profile1StartRecord()); a != "slot-margin" {
		t.Fatalf("wired start record anchor %v, want slot-margin", a)
	}
	if pt, ok := e.p1Timer.headerTime(child.Hash()); !ok || pt != 1700000800 {
		t.Fatalf("header time %d %v, want 1700000800", pt, ok)
	}
	if _, ok := e.p1Timer.headerTime(types.Hash{0x01}); ok {
		t.Fatal("an unknown header was found")
	}

	// Not profile 1, or I = 0: nothing wired.
	s2, h2 := newTestServiceWithDB(t, setup)
	s2.wireProfile1ViewTimer()
	h2.chainConfig = &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{BaseTimeoutMs: 6000, MaxTimeoutMs: 30000}}
	s2.wireProfile1ViewTimer()
	if h2.Engine().p1Timer != nil {
		t.Fatal("timer wired without a profile-1 interval")
	}

	// Profile 1 with I > 0 but no genesis header stored, or no database:
	// not wired, and the start record says "entry".
	for _, noDB := range []bool{false, true} {
		s3, h3 := newTestServiceWithDB(t, setup)
		h3.chainConfig = h.chainConfig
		if noDB {
			s3.db = nil
		}
		s3.wireProfile1ViewTimer()
		if h3.Engine().profile1ViewTimerAnchored() {
			t.Fatalf("timer wired without a genesis header (no db: %v)", noDB)
		}
		if a := am46RecordAnchor(s3.profile1StartRecord()); a != "entry" {
			t.Fatalf("unwired start record anchor %v, want entry (no db: %v)", a, noDB)
		}
	}
}

// TestProfile1AM46AnchorDropsSubMillisecond: an entry with a sub-ms part
// arms exactly the AM46a deadline of the entry's whole millisecond, with no
// sub-millisecond remainder, whichever term wins.
func TestProfile1AM46AnchorDropsSubMillisecond(t *testing.T) {
	v := loadAM46(t)
	for _, r := range v.AnchorRows {
		if r.BlockIntervalMs == 0 {
			continue
		}
		now, parent := time.Unix(0, int64(r.EntryMs)*int64(time.Millisecond)+700_000), r.ParentTime
		e, _ := am46Engine(t, v, r.BlockIntervalMs, &now, &parent)
		e.mu.Lock()
		e.roundState.consecutiveTimeouts = r.C
		err := e.advanceToView(e.roundState.CurrentView() + 1)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		d := e.Pacemaker().Deadline()
		if uint64(d.UnixMilli()) != r.AM46aDeadlineMs || d.UnixNano()%int64(time.Millisecond) != 0 {
			t.Errorf("row %d %s: deadline %d ns, want exactly %d ms (%s)", r.Row, r.Name, d.UnixNano(), r.AM46aDeadlineMs, r.AM46aTerm)
		}
	}
}

// TestProfile1AM46AnchoredDeadlineIsMonotonic: on the real clock the
// view-entry and restart deadlines are entry + offset + timeout and carry
// the entry's monotonic reading, so a wall-clock step does not move them.
func TestProfile1AM46AnchoredDeadlineIsMonotonic(t *testing.T) {
	v := loadAM46(t)
	var parent uint64
	unused := time.Time{}
	for _, arm := range []string{"view entry", "restart"} {
		e, _ := am46Engine(t, v, 8000, &unused, &parent)
		e.p1Timer.now = nil // time.Now, with a monotonic reading
		before := time.Now()
		e.mu.Lock()
		if arm == "view entry" {
			if err := e.advanceToView(e.roundState.CurrentView() + 1); err != nil {
				e.mu.Unlock()
				t.Fatal(err)
			}
		}
		e.mu.Unlock()
		if arm == "restart" {
			e.RestoreState(10, am46LockQC(), GenesisQC(), 4)
		}
		after := time.Now()
		d := e.Pacemaker().Deadline()
		if !strings.Contains(d.String(), " m=") {
			t.Fatalf("%s: deadline %v has no monotonic reading", arm, d)
		}
		base := e.Pacemaker().TimeoutDuration(0)
		// entry <= anchor <= entry + I (plus at most 1 ms grid rounding).
		if d.Sub(before) < base-time.Millisecond || d.Sub(after) > base+8*time.Second {
			t.Fatalf("%s: deadline %v outside [entry + base, entry + I + base]", arm, d.Sub(before))
		}
	}
}

// TestProfile1AM46CaughtUpVoteNotAnchored: leaving catch-up with a standing
// proposal votes and sends no Timeout, so only the announce (a) re-arm sets
// the timer: it is now + base_eff (c = 5, deep in back-off), not anchored.
func TestProfile1AM46CaughtUpVoteNotAnchored(t *testing.T) {
	v := loadAM46(t)
	setup := newTestSetup(t, 4)
	view := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, view)
	blk := am42Standing(t, e, setup, view, true)
	drainOutputs(out)
	r := v.UnanchoredArms[0]
	now := time.UnixMilli(int64(r.NowMs))
	lock := e.LockedQC().BlockHash
	e.SetProfile1ViewTimer(v.Constants.GenesisTime, r.BlockIntervalMs, func(h types.Hash) (uint64, bool) {
		return r.ParentTime, h == lock
	})
	e.p1Timer.now = func() time.Time { return now }
	before := time.Now()
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	got := drainOutputs(out)
	if vote := findVote(got); vote == nil || vote.View != view || vote.BlockHash != blk {
		t.Fatalf("no vote on the standing proposal: %+v", got)
	}
	if countOutputs(got, OutputBroadcast, MsgTimeout) != 0 {
		t.Fatal("Timeout sent although the node voted")
	}
	am46CheckUnanchored(t, "announce (a) with a vote", e, before, r.AnchoredWouldBeMs)
}

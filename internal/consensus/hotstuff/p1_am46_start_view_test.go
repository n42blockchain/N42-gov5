// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM46 start arm (coordinator ruling M1): a fresh genesis start at view 1
// and a restart whose persisted view is 1 arm anchor + base_eff, with
// P = G, instead of the unanchored InitEngine arm.

package hotstuff

import (
	"context"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// TestProfile1AM46StartArm: the start arm at view 1 on the AM46 constants
// (G = 1700000000, I = 8000, base_eff 6000, n = 4). parent 0 is the
// genesis QC lock (zero hash, never looked up: P = 0); parent G is a lock
// naming a header stamped G. Both give sP = 0. The persisted c of a
// restart at view 1 never lengthens the arm: it is base_eff.
func TestProfile1AM46StartArm(t *testing.T) {
	v := loadAM46(t)
	const (
		g    = uint64(1700000000)
		iv   = uint64(8000)
		base = uint64(6000)
	)
	if v.Constants.GenesisTime != g || v.Constants.EffectiveBaseMs != base || v.Constants.N != 4 {
		t.Fatalf("AM46 constants changed: %+v", v.Constants)
	}
	cases := []struct {
		name       string
		parent     uint64
		entryMs    uint64
		c          uint32
		anchorMs   uint64
		deadlineMs uint64
	}{
		{"fresh genesis, genesis QC lock, mid slot 0", 0, 1700000001500, 0, 1700000008000, 1700000014000},
		{"fresh genesis, lock names the genesis header (P = G)", g, 1700000001500, 0, 1700000008000, 1700000014000},
		{"fresh genesis, launch 1 s before G (cap)", 0, 1699999999000, 0, 1700000007000, 1700000013000},
		{"fresh genesis, entry in the guard before slot 1 (cap)", 0, 1700000007500, 0, 1700000015500, 1700000021500},
		{"restart at view 1, persisted c = 4", 0, 1700000020300, 4, 1700000024000, 1700000030000},
	}
	for _, tc := range cases {
		if got := params.Profile1ViewAnchorMs(g, iv, tc.parent, tc.entryMs); got != tc.anchorMs {
			t.Fatalf("%s: anchor %d, want %d", tc.name, got, tc.anchorMs)
		}
		if tc.deadlineMs != tc.anchorMs+base {
			t.Fatalf("%s: deadline %d is not anchor + base_eff", tc.name, tc.deadlineMs)
		}
		now, parent := time.UnixMilli(int64(tc.entryMs)), tc.parent
		e, _ := am46Engine(t, v, iv, &now, &parent)
		e.mu.Lock()
		if tc.parent == 0 {
			e.roundState.lockedQC = GenesisQC()
		}
		e.roundState.consecutiveTimeouts = tc.c
		e.mu.Unlock()
		e.armStartView()
		if view := e.CurrentView(); view != 1 {
			t.Fatalf("%s: view %d, want 1", tc.name, view)
		}
		d := e.Pacemaker().Deadline()
		if uint64(d.UnixMilli()) != tc.deadlineMs || d.UnixNano()%int64(time.Millisecond) != 0 {
			t.Errorf("%s: deadline %d ns, want exactly %d ms", tc.name, d.UnixNano(), tc.deadlineMs)
		}
	}

	// I = 0: nothing is wired, and the start arm leaves the deadline alone.
	now, parent := time.UnixMilli(1700000001500), uint64(0)
	e, _ := am46Engine(t, v, 0, &now, &parent)
	before := e.Pacemaker().Deadline()
	e.armStartView()
	if after := e.Pacemaker().Deadline(); !after.Equal(before) {
		t.Fatalf("I = 0: start arm moved the deadline from %v to %v", before, after)
	}
}

// TestProfile1AM46StartArmFromService: Start's sequence (wire, then
// recoverState) leaves a fresh start on armStartView's arm and a restart
// whose persisted view is 1 on RestoreState's arm (the same deadline with
// a genesis lock), neither on the InitEngine arm:
// the deadline is anchor + base_eff with entry <= anchor <= entry + I, and
// the anchor is a slot start of the genesis grid unless the cap holds it
// at entry + I.
func TestProfile1AM46StartArmFromService(t *testing.T) {
	const (
		g  = uint64(1700000000)
		iv = uint64(8000)
	)
	for _, restart := range []bool{false, true} {
		setup := newTestSetup(t, 4)
		s, h := newTestServiceWithDB(t, setup)
		h.chainConfig = &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{
			BlockIntervalMs: iv, BaseTimeoutMs: 6000, MaxTimeoutMs: 30000,
		}}
		// As InitEngine does on a profile-1 chain: start-up refuses a
		// profile-1 config without the genesis set in the engine.
		h.Engine().SetProfile1(setup.vs)
		genesis := &block.Header{Number: uint256.NewInt(0), Difficulty: uint256.NewInt(0), Time: g}
		if err := s.db.Update(context.Background(), func(tx kv.RwTx) error {
			rawdb.WriteHeader(tx, genesis)
			return rawdb.WriteCanonicalHash(tx, genesis.Hash(), 0)
		}); err != nil {
			t.Fatal(err)
		}
		if restart {
			if err := s.JournalVote(&ConsensusState{
				View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), ConsecutiveTimeouts: 1,
			}); err != nil {
				t.Fatal(err)
			}
		}
		e := h.Engine()
		initArm := e.Pacemaker().Deadline()
		time.Sleep(2 * time.Millisecond) // the InitEngine arm is strictly earlier
		before := time.Now()
		s.wireProfile1ViewTimer()
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		after := time.Now()
		if view := e.CurrentView(); view != 1 {
			t.Fatalf("restart %v: view %d, want 1", restart, view)
		}
		base := e.Pacemaker().TimeoutDuration(0)
		d := e.Pacemaker().Deadline()
		if !d.After(initArm) || d.Before(before.Add(base)) || d.After(after.Add(base+time.Duration(iv)*time.Millisecond)) {
			t.Fatalf("restart %v: deadline %v not in [wire + base_eff, wire + I + base_eff] (InitEngine arm %v)", restart, d, initArm)
		}
		if restart {
			e.mu.Lock()
			c := e.roundState.ConsecutiveTimeouts()
			e.mu.Unlock()
			if c != 1 {
				t.Fatalf("restart: journalled c = 1 restored as %d", c)
			}
		}
		anchorMs := uint64(d.Add(-base).UnixMilli())
		onGrid := (anchorMs-g*1000)%iv == 0
		capped := anchorMs >= uint64(before.UnixMilli())+iv && anchorMs <= uint64(after.UnixMilli())+iv
		if !onGrid && !capped {
			t.Fatalf("restart %v: anchor %d neither a slot start nor entry + I", restart, anchorMs)
		}
	}
}

// TestProfile1AM46AnnounceStartViewReplacesRestartArm (review N4): after a
// restart, RestoreState arms anchor + base_eff; once the first peer is
// up, AnnounceStartView (AM42 item 1 for the start view) replaces that arm
// with now + base_eff, unanchored, and sends Timeout(v) at once. The leader
// of the start view announces nothing, so its anchored restart arm stands.
// Restart vector row c = 4: I = 8000, P = G + 800, restart 1700000801500,
// anchor 1700000808000, deadline 1700000814000.
func TestProfile1AM46AnnounceStartViewReplacesRestartArm(t *testing.T) {
	v := loadAM46(t)
	const (
		iv         = uint64(8000)
		parentTime = uint64(1700000800)
		restartMs  = uint64(1700000801500)
		c          = uint32(4)
		anchorMs   = uint64(1700000808000)
		deadlineMs = uint64(1700000814000)
	)
	if got := params.Profile1ViewAnchorMs(v.Constants.GenesisTime, iv, parentTime, restartMs); got != anchorMs ||
		deadlineMs != anchorMs+v.Constants.EffectiveBaseMs {
		t.Fatalf("anchor %d, want %d; deadline %d not anchor + base_eff", got, anchorMs, deadlineMs)
	}
	for _, leads := range []bool{false, true} {
		now, parent := time.UnixMilli(int64(restartMs)), parentTime
		e, _ := am46Engine(t, v, iv, &now, &parent)
		out := make(chan EngineOutput, 256)
		e.mu.Lock()
		e.outputCh = out
		e.mu.Unlock()
		// The start view: the first view >= 10 this node does (not) lead.
		view := ViewNumber(10)
		for (e.LeaderForView(view, e.validatorSet()) == e.myIndex) != leads {
			view++
		}
		e.RestoreState(view, am46LockQC(), GenesisQC(), c)
		if got := uint64(e.Pacemaker().Deadline().UnixMilli()); got != deadlineMs {
			t.Fatalf("leads %v: restart deadline %d, want %d", leads, got, deadlineMs)
		}
		drainOutputs(out)
		before := time.Now()
		sent, err := e.AnnounceStartView(view)
		if err != nil {
			t.Fatal(err)
		}
		timeouts := am46OwnTimeouts(drainOutputs(out))
		if leads {
			if sent || len(timeouts) != 0 {
				t.Fatalf("leader of the start view announced: sent %v, Timeouts %v", sent, timeouts)
			}
			if got := uint64(e.Pacemaker().Deadline().UnixMilli()); got != deadlineMs {
				t.Fatalf("leader: deadline %d, want the anchored restart arm %d", got, deadlineMs)
			}
			continue
		}
		if !sent || len(timeouts) != 1 || timeouts[0] != view {
			t.Fatalf("announce: sent %v, Timeouts %v, want Timeout(%d)", sent, timeouts, view)
		}
		am46CheckUnanchored(t, "announce start view", e, before, deadlineMs)
		if e.roundState.ConsecutiveTimeouts() < c {
			t.Fatalf("announce lowered c to %d", e.roundState.ConsecutiveTimeouts())
		}
	}
}

// TestProfile1AM46RestartAboveViewOneEndsOnRestoreArm: a restart at a view
// above 1 ends with RestoreState's arm, not armStartView's. Start wires
// the timer (armStartView sees the genesis lock: P = 0) and then restores
// the journalled state (the lock names a recent block, P = G + 800).
// I = 8000, G = 1700000000, base_eff 6000, c = 4, local clock 1700000795000
// (just behind the lock's block): with P = 0 the anchor is slot 100,
// 1700000800000 (deadline 1700000806000); with P = G + 800 (sP = 100) the
// slot 101 start 1700000808000 is capped at entry + I = 1700000803000
// (deadline 1700000809000).
func TestProfile1AM46RestartAboveViewOneEndsOnRestoreArm(t *testing.T) {
	v := loadAM46(t)
	const (
		iv           = uint64(8000)
		parentTime   = uint64(1700000800)
		restartMs    = uint64(1700000795000)
		startArmMs   = uint64(1700000806000)
		restoreArmMs = uint64(1700000809000)
	)
	if got := params.Profile1ViewAnchorMs(v.Constants.GenesisTime, iv, parentTime, restartMs); got+v.Constants.EffectiveBaseMs != restoreArmMs {
		t.Fatalf("restore anchor %d + base_eff is not %d", got, restoreArmMs)
	}
	if got := params.Profile1ViewAnchorMs(v.Constants.GenesisTime, iv, 0, restartMs); got+v.Constants.EffectiveBaseMs != startArmMs {
		t.Fatalf("start anchor %d + base_eff is not %d", got, startArmMs)
	}
	now, parent := time.UnixMilli(int64(restartMs)), parentTime
	e, _ := am46Engine(t, v, iv, &now, &parent)
	e.mu.Lock()
	e.roundState.lockedQC = GenesisQC() // Start: nothing restored yet
	e.mu.Unlock()
	e.armStartView()
	if got := uint64(e.Pacemaker().Deadline().UnixMilli()); got != startArmMs {
		t.Fatalf("armStartView deadline %d, want %d", got, startArmMs)
	}
	e.RestoreState(ViewNumber(7), am46LockQC(), GenesisQC(), 4)
	if view := e.CurrentView(); view != 7 {
		t.Fatalf("view %d, want 7", view)
	}
	if got := uint64(e.Pacemaker().Deadline().UnixMilli()); got != restoreArmMs {
		t.Fatalf("restart deadline %d, want RestoreState's arm %d", got, restoreArmMs)
	}
}

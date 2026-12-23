//go:build !race

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Floor entry on the real libp2p fleet of zz_allowlist_fleet_test.go, which is
// not built under the race detector.

package hotstuff

import (
	"sync"
	"testing"
	"time"
)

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

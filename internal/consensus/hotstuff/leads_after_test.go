// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import "testing"

// TestLeadsAfter: the prediction is the leader of the view after the
// parent's, or of the current view when that is later; an observer and a
// removed validator lead nothing.
func TestLeadsAfter(t *testing.T) {
	setup := newTestSetup(t, 4)
	engines := make([]*ConsensusEngine, 4)
	for i := range engines {
		engines[i], _ = newTestEngine(t, setup, i)
	}
	for parent := ViewNumber(1); parent < 40; parent++ {
		want := engines[0].LeaderForView(parent+1, engines[0].validatorSet())
		for i, e := range engines {
			if got := e.LeadsAfter(parent); got != (ValidatorIndex(i) == want) {
				t.Fatalf("parent view %d: validator %d leads = %v, leader of the next view is %d", parent, i, got, want)
			}
		}
	}
	e := engines[0]
	cur := e.roundState.CurrentView()
	if e.LeadsAfter(0) != (e.LeaderForView(max(cur, 1), e.validatorSet()) == 0) {
		t.Fatal("a parent view behind the current one must be judged at the current view")
	}
	e.removed = true
	for parent := ViewNumber(1); parent < 40; parent++ {
		if e.LeadsAfter(parent) {
			t.Fatal("a removed validator leads nothing")
		}
	}
}

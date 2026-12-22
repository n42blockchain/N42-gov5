// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The leader of the view the engine starts in builds for it (mxb1/mxb2:
// m0 led VIEW 1 at genesis and built nothing, because production was only
// triggered by OutputViewChanged). Profile 1 only.

package hotstuff

import (
	"testing"
	"time"
)

func startViewFixture(t *testing.T, profile1 bool) (*Service, *ConsensusEngine, *retryTestProducer, *parentAppliedFixture) {
	t.Helper()
	f, e, fetcher, producer := newProductionRetryFixture(t) // validator 0 leads view 4
	if profile1 {
		e.SetProfile1(e.validatorSet())
	}
	f.setApplied(t, 14527898, f.locked)
	fetcher.applied.Store(true)
	return f.svc, e, producer, f
}

func TestProfile1LeaderBuildsInStartView(t *testing.T) {
	s, e, producer, f := startViewFixture(t, true)
	if !e.IsCurrentLeader() {
		t.Fatalf("fixture: validator 0 does not lead start view %d", e.CurrentView())
	}
	s.wg.Add(1)
	go s.processOutputs()
	select {
	case parent := <-producer.parents:
		if parent != f.locked {
			t.Fatal("start-view build used a parent other than the locked block")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the leader of the start view built nothing")
	}
}

// A refused view (here: the floor covers it) builds nothing at start.
func TestProfile1StartViewBuildHonoursRefusal(t *testing.T) {
	s, e, producer, _ := startViewFixture(t, true)
	e.SetOperatorVoteFloor(uint64(e.CurrentView()))
	s.wg.Add(1)
	go s.processOutputs()
	select {
	case <-producer.parents:
		t.Fatal("built in a start view at or below the vote floor")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestNonProfile1NoStartViewBuild(t *testing.T) {
	s, _, producer, _ := startViewFixture(t, false)
	s.wg.Add(1)
	go s.processOutputs()
	select {
	case <-producer.parents:
		t.Fatal("a non-profile-1 chain built in its start view")
	case <-time.After(100 * time.Millisecond):
	}
}

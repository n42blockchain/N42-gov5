// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile 1: a member that may not vote in view v (AM43 abstention or vote
// floor, E7a own Timeout(v) sent) builds, seals and pushes no block for v.
// Regression for the stk1 B1 leg: an abstaining node3 kept sealing and
// direct-pushing blocks for its leader views; peers re-proposed them.

package hotstuff

import (
	"fmt"
	"testing"
	"time"

	prometheus "github.com/n42blockchain/N42/common/metrics"

	"github.com/n42blockchain/N42/common/block"
)

func productionRefusedCount(reason, stage string) uint64 {
	return prometheus.GetOrCreateCounter(fmt.Sprintf(
		`hotstuff_production_refused_total{reason=%q,stage=%q}`, reason, stage)).Get()
}

func TestP1ProductionRefusedReasons(t *testing.T) {
	defer SetSignJournalAllForTest(false)() // the profile-1 gate alone
	setup := newTestSetup(t, 4)

	plain, _ := newTestEngine(t, setup, 0)
	plain.StartNoJournalAbstain()
	if r := plain.ProductionRefused(5); r != "" {
		t.Fatalf("non-profile-1 engine refused production: %q", r)
	}

	e, _ := newP1Engine(t, setup, 0)
	if r := e.ProductionRefused(5); r != "" {
		t.Fatalf("healthy member refused production: %q", r)
	}
	e.mu.Lock()
	e.roundState.RecordTimeoutView(5)
	e.mu.Unlock()
	if r := e.ProductionRefused(5); r != "timed_out_view" {
		t.Fatalf("after Timeout(5): %q, want timed_out_view", r)
	}
	if r := e.ProductionRefused(6); r != "" {
		t.Fatalf("view 6 after Timeout(5) refused: %q", r)
	}

	floor, _ := newP1Engine(t, setup, 0)
	floor.SetOperatorVoteFloor(10)
	if r := floor.ProductionRefused(10); r != "vote_floor" {
		t.Fatalf("view at the floor: %q, want vote_floor", r)
	}
	if r := floor.ProductionRefused(11); r != "" {
		t.Fatalf("view above the floor refused: %q", r)
	}

	abstain, _ := newP1Engine(t, setup, 0)
	abstain.StartNoJournalAbstain()
	if r := abstain.ProductionRefused(1 << 20); r != "no_journal_abstain" {
		t.Fatalf("abstaining member: %q, want no_journal_abstain", r)
	}
}

// The service asks the producer for nothing -- neither a view-change build,
// a rebuild nor a speculative build -- while the member may not vote.
func TestP1ServiceDoesNotBuildWhileAbstaining(t *testing.T) {
	s, setup, producer := hsTNewOutputService(t)
	ce := s.engine.Engine()
	ce.SetProfile1(setup.vs)
	view := ce.CurrentView()
	for !ce.IsCurrentLeader() {
		view++
		ce.mu.Lock()
		err := ce.advanceToView(view)
		ce.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	ce.StartNoJournalAbstain()
	lock := ce.LockedQC().BlockHash

	before := productionRefusedCount("no_journal_abstain", "trigger")
	s.handleOutput(EngineOutput{Type: OutputRebuild, View: view, Hash: lock}, time.Time{})
	s.triggerBlockProduction(view, lock)
	if len(producer.triggered) != 0 {
		t.Fatalf("abstaining leader triggered %d builds", len(producer.triggered))
	}
	if s.pendingProduction != nil {
		t.Fatal("a refused build left a pending production retry")
	}
	if got := productionRefusedCount("no_journal_abstain", "trigger") - before; got != 2 {
		t.Fatalf("trigger refusals counted %d, want 2", got)
	}
	specBefore := productionRefusedCount("no_journal_abstain", "speculative")
	s.handleOutput(EngineOutput{Type: OutputSpeculativeBuild, View: view + 1, Hash: lock}, time.Time{})
	if productionRefusedCount("no_journal_abstain", "speculative")-specBefore != 1 {
		t.Fatal("speculative build not refused")
	}

	// Control: with an operator floor below the view the leader builds.
	ce.SetOperatorVoteFloor(view - 1)
	s.triggerBlockProduction(view, lock)
	if len(producer.triggered) != 1 {
		t.Fatalf("leader allowed to vote did not build (%d)", len(producer.triggered))
	}
}

// Seal refuses a block for a view the member timed out in, and the miner's
// push gate refuses an already-sealed one once the member times out in its
// view.
func TestP1SealAndPushRefusedAfterOwnTimeout(t *testing.T) {
	f := newP1Fixture(t)
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	const view = 3
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	parent := f.chainOf(1)[1]

	results := make(chan block.IBlock, 1)
	if err := f.hs.Seal(f.chain, block.NewBlock(f.child(parent, view, nil), nil), results, make(chan struct{})); err != nil {
		t.Fatalf("seal before the timeout: %v", err)
	}
	sealed := <-results
	if f.hs.SealedPushRefused(sealed.Header()) {
		t.Fatal("push refused before the timeout")
	}

	e.mu.Lock()
	e.roundState.RecordTimeoutView(view)
	e.mu.Unlock()
	if !f.hs.SealedPushRefused(sealed.Header()) {
		t.Fatal("sealed block for a timed-out view not refused at push")
	}
	before := productionRefusedCount("timed_out_view", "seal")
	if err := f.hs.Seal(f.chain, block.NewBlock(f.child(parent, view, nil), nil), results, make(chan struct{})); err == nil {
		t.Fatal("sealed a block for a view this member timed out in")
	}
	if productionRefusedCount("timed_out_view", "seal")-before != 1 {
		t.Fatal("seal refusal not counted")
	}
	// The next view is unaffected.
	if f.hs.SealedPushRefused(f.child(parent, view+1, nil)) {
		t.Fatal("push refused for a view the member did not time out in")
	}
}

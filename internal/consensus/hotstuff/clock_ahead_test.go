// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// A proposal whose block lies ahead of the clock beyond the bound gives one
// warning a view, naming the difference, whether the body or the proposal
// comes first. A block nobody proposed and a block within the bound give none.
func TestProfile1ProposalAheadOfClockWarnsOnceAView(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	f := newP1Fixture(t)
	parent := f.chainOf(1)[1]
	ahead, other := f.seal(f.child(parent, view, nil)), f.child(parent, view, nil)
	other.Time += p1TestSlot
	f.seal(other)
	slot := time.Unix(int64(ahead.Time), 0)

	start := func(now time.Time) (check func(*block.Header), propose func(ViewNumber), e *ConsensusEngine) {
		leader := int(LeaderForViewWithTenure(view, setup.vs, 8))
		e, _ = newP1Engine(t, setup, (leader+1)%4)
		e.leaderTenure = 8
		e.ahead.now = func() time.Time { return now }
		e.mu.Lock()
		if err := e.advanceToView(view); err != nil {
			t.Fatal(err)
		}
		e.mu.Unlock()
		f.hs.lock.Lock()
		f.hs.engine = e
		f.hs.lock.Unlock()
		check = func(h *block.Header) { _ = f.hs.VoteGateHeaderCheck(f.chain, h, now) }
		propose = func(v ViewNumber) {
			justify := p1VoteQC(t, setup, p1TestIdentity, 1, parent.Hash())
			if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, ahead.Hash(), justify, leader)); err != nil {
				t.Fatal(err)
			}
		}
		return check, propose, e
	}
	warned := func(f func()) uint64 {
		before := metricProposalAheadOfClock.Get()
		f()
		return metricProposalAheadOfClock.Get() - before
	}

	now := slot.Add(-3500 * time.Millisecond)
	for _, bodyFirst := range []bool{true, false} {
		check, propose, e := start(now)
		if n := warned(func() { check(other) }); n != 0 {
			t.Fatal("warned about a block nobody proposed")
		}
		n := warned(func() {
			if bodyFirst {
				check(ahead)
			}
			propose(view)
			check(ahead)
			propose(view)
		})
		if n != 1 || e.ahead.warnedView != view || e.ahead.warnedMs != 3500 {
			t.Fatalf("body first %v: %d warnings, view %d, %d ms; want one for view %d and 3500 ms", bodyFirst, n, e.ahead.warnedView, e.ahead.warnedMs, view)
		}
		// The next view: one more, also without another check of the block.
		e.mu.Lock()
		if err := e.advanceToView(view + 1); err != nil {
			t.Fatal(err)
		}
		e.mu.Unlock()
		if n := warned(func() { propose(view + 1); propose(view + 1) }); n != 1 {
			t.Fatalf("body first %v: %d warnings in the next view, want 1", bodyFirst, n)
		}
	}

	check, propose, _ := start(slot.Add(-2 * time.Second))
	if n := warned(func() { check(ahead); propose(view) }); n != 0 {
		t.Fatal("warned within the bound")
	}

	_, _, e := start(now)
	for i := range 3 * maxAheadBlocks {
		e.noteBlockAhead(types.Hash{1, byte(i)}, ahead.Time, now)
	}
	if n := len(e.ahead.blocks); n != maxAheadBlocks {
		t.Fatalf("%d blocks kept, want %d", n, maxAheadBlocks)
	}
}

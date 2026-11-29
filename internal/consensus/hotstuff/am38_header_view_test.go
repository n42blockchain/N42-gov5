// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// AM38 item 6: on profile 1 the Round-1 vote for a view-v proposal justified
// by a view-j QC requires the block header's view h to satisfy j < h <= v.
// A re-proposal (F6) keeps its older header and is still voted.
func TestAM38Profile1HeaderViewRange(t *testing.T) {
	const view, justifyView = 4, 2
	for _, tc := range []struct {
		name       string
		headerView ViewNumber
		votes      int
	}{
		{"fresh", view, 1},
		{"re-proposal", view - 1, 1},
		{"at justify view", justifyView, 0},
		{"below justify view", justifyView - 1, 0},
		{"above proposal view", view + 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			block, parent := types.Hash{0xD1}, types.Hash{0xD0}
			e, ch := newP1Engine(t, setup, 0)
			e.mu.Lock()
			if err := e.advanceToView(view); err != nil {
				t.Fatal(err)
			}
			e.mu.Unlock()
			drainOutputs(ch)

			justify := p1VoteQC(t, setup, p1TestIdentity, justifyView, parent)
			leader := int(e.LeaderForView(view, setup.vs))
			if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, view, block, justify, leader)); err != nil {
				t.Fatal(err)
			}
			before := refusedCount("header_view")
			e.noteProfile1HeaderView(block, tc.headerView) // the vote-time header check
			p1Event(t, e, EventBlockImported, parent, types.Hash{})
			p1Event(t, e, EventBlockChecked, block, parent)
			if n := p1Votes(ch, MsgVote); n != tc.votes {
				t.Fatalf("header view %d, justify %d, proposal %d: %d votes, want %d",
					tc.headerView, justifyView, view, n, tc.votes)
			}
			refused := refusedCount("header_view") - before
			if want := uint64(1 - tc.votes); refused != want {
				t.Fatalf("header_view refusals counted %d, want %d", refused, want)
			}
		})
	}
}

// A profile-1 block whose header view was never recorded by the vote-time
// check gets no vote.
func TestAM38Profile1UnrecordedHeaderViewNoVote(t *testing.T) {
	setup := newTestSetup(t, 4)
	block, parent := types.Hash{0xD3}, types.Hash{0xD2}
	e, ch := newP1Engine(t, setup, 0)
	e.mu.Lock()
	if err := e.advanceToView(2); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	drainOutputs(ch)
	justify := p1VoteQC(t, setup, p1TestIdentity, 1, parent)
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, 2, block, justify, int(e.LeaderForView(2, setup.vs)))); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: block, ParentHash: parent}); err != nil {
		t.Fatal(err)
	}
	if n := p1Votes(ch, MsgVote); n != 0 {
		t.Fatalf("voted with no recorded header view: %d", n)
	}
}

// The vote-time header check records the view the header carries.
func TestAM38VoteGateRecordsHeaderView(t *testing.T) {
	f := newP1Fixture(t)
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()

	parent := f.chainOf(1)[1]
	valid := f.seal(f.child(parent, 2, nil))
	if err := f.hs.VoteGateHeaderCheck(f.chain, valid, time.Unix(int64(valid.Time), 0)); err != nil {
		t.Fatalf("valid header refused: %v", err)
	}
	if v, ok := e.profile1HeaderView(valid.Hash()); !ok || v != 2 {
		t.Fatalf("recorded header view = (%d, %v), want (2, true)", v, ok)
	}
}

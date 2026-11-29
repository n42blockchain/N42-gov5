// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile 1, own proposals only (B1, B2, B3, E6): a leader proposes only the
// block it built and sealed for its own current view. Regression for the
// stk1 B1 leg, where peers re-proposed an abstaining node's pushed blocks.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

func TestP1LeaderProposesOnlyOwnViewBlock(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	probe, _ := newP1Engine(t, setup, 0)
	leader := int(probe.LeaderForView(view, setup.vs))
	e, out := newP1Engine(t, setup, leader)
	e.mu.Lock()
	if err := e.advanceToView(view); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	drainOutputs(out)

	// Another view's block (another leader's pushed sibling, or this node's
	// own block of an earlier view), and a block never sealed here.
	foreign, unknown, own := types.Hash{0xA4}, types.Hash{0xA9}, types.Hash{0xA5}
	e.noteProfile1HeaderView(foreign, view-1)
	before := metricProposalHeaderView.Get()
	for _, h := range []types.Hash{foreign, unknown} {
		if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h}); err != nil {
			t.Fatal(err)
		}
	}
	outs := drainOutputs(out)
	if p := am38RecertProposal(outs); p != nil {
		t.Fatalf("proposed %x, which is not this leader's block for view %d", p.BlockHash[:2], view)
	}
	if r := am38Rebuilds(outs); len(r) != 1 || r[0].View != view {
		t.Fatalf("rebuild requests %+v, want one for view %d", r, view)
	}
	if metricProposalHeaderView.Get()-before != 2 {
		t.Fatal("dropped proposals not counted")
	}

	e.noteProfile1HeaderView(own, view) // Seal records the leader's own block
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: own}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != own || p.View != view {
		t.Fatalf("own block for the view not proposed: %+v", p)
	}
}

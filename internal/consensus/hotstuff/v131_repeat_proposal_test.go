// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// v1.3.1 G3: a relayed repeat of the same signed proposal carrying another
// justify does not overwrite the first justify accepted for the view.
func TestV131RepeatProposalKeepsFirstJustify(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := v131FollowerAt(t, setup, 3)
	blk, parent, other := types.Hash{0x81}, types.Hash{0x82}, types.Hash{0x83}
	leader := int(LeaderForView(v, setup.vs))
	first := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-2, parent), leader)
	if err := p1Deliver(e, MsgProposal, first); err != nil {
		t.Fatal(err)
	}
	// Same signature, same (view, block); a different justify of the same view.
	repeat := *first
	repeat.JustifyQC = p1VoteQC(t, setup, p1TestIdentity, v-2, other)
	if err := p1Deliver(e, MsgProposal, &repeat); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	jb, jv := e.pendingJustifyBlocks[v], e.pendingJustifyViews[v]
	e.mu.Unlock()
	if jb != parent || jv != v-2 {
		t.Fatalf("justify after the repeat: block %x view %d, want the first (%x, %d)", jb[:2], jv, parent[:2], v-2)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Executed(t, e, blk, parent) // executed locally
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("votes for the block extending the first justify: %d, want 1", n)
	}
}

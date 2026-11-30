// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A block this voter imported (A, header view v) is reverted on the
// execution side by a branch switch, then re-proposed with the same hash by
// the same leader in a later view (tenure 1: leader(v+n) == leader(v)).
// importedBlocks and notifiedImports are not cleared on an unwind, so the
// engine still counts A as imported. This pins what that does: the voter
// votes Round 1 and casts its CommitVote at once, without waiting for a new
// import. A is the same content it executed and checked before, so it
// cannot be an invalid block; the commit re-applies it through
// CommitToCanonical / knownBlockNeedsAuthorizedReplay. No missed vote, no
// stall -- the stale flag only skips the wait. Clearing the flags on unwind
// is a v1.4 item.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

func TestP1RevertedBlockReproposedSameHash(t *testing.T) {
	setup := newTestSetup(t, 4)
	const (
		v1 ViewNumber = 5
		v2 ViewNumber = 9 // n = 4, tenure 1: same leader as view 5
	)
	leader := int(LeaderForViewWithTenure(v1, setup.vs, 1))
	if int(LeaderForViewWithTenure(v2, setup.vs, 1)) != leader {
		t.Fatal("test setup: views 5 and 9 have different leaders")
	}
	voterIdx := (leader + 1) % int(setup.vs.Len())
	e, out := newP1Engine(t, setup, voterIdx)
	e.SetTwoPhaseVote(true)

	parent, a := types.Hash{0xB0}, types.Hash{0xA1}
	justify := p1VoteQC(t, setup, p1TestIdentity, v1-1, parent)

	// View 5: A proposed, checked, voted, imported. The view then fails.
	e.mu.Lock()
	if err := e.advanceToView(v1); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	drainOutputs(out)
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v1, a, justify, leader)); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Event(t, e, EventBlockChecked, a, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("view %d: %d Round-1 votes, want 1", v1, n)
	}
	p1Event(t, e, EventBlockImported, a, parent)
	drainOutputs(out)

	// A is reverted on the execution side (invisible to the engine) and the
	// fleet moves on to view 9, whose leader re-proposes A with the same hash.
	e.mu.Lock()
	if err := e.advanceToView(v2); err != nil {
		t.Fatal(err)
	}
	stale := e.importedBlocks[a]
	e.mu.Unlock()
	if !stale {
		t.Fatal("test premise: A should still be marked imported after the unwind")
	}
	drainOutputs(out)
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v2, a, justify, leader)); err != nil {
		t.Fatal(err)
	}
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("view %d: %d Round-1 votes for the re-proposed A, want 1 (no stall)", v2, n)
	}

	// The PrepareQC for A in view 9: the CommitVote is cast at once, from the
	// stale import mark -- no new import event is needed.
	pqc := p1VoteQC(t, setup, p1TestIdentity, v2, a)
	if err := p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: v2, BlockHash: a, QC: pqc}); err != nil {
		t.Fatal(err)
	}
	if n := p1Votes(out, MsgCommitVote); n != 1 {
		t.Fatalf("view %d: %d CommitVotes for A, want 1", v2, n)
	}
}

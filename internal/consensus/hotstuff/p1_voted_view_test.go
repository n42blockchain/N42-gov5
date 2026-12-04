// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile 1: the leader's block for view v is its Round-1 commitment in v.
// A node that restarts into a view it already proposed in (the journal
// restores LastVotedView/LastVotedHash) must not seal, push or propose a
// second, different block for that view. The same block is still allowed
// (a re-push or re-proposal of the committed block).

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// The production gate: a hash-less stage (trigger, speculative, retry)
// is refused in a voted view, a known block only when it is not the one
// voted for.
func TestP1ProductionRefusedInVotedView(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	h1, h2 := types.Hash{0xC1}, types.Hash{0xC2}
	e, _ := p1LeaderAt(t, setup, view, 1)
	if r := e.ProductionRefused(view); r != "" {
		t.Fatalf("fresh leader refused: %q", r)
	}
	e.RestoreVoteCommitments(view, h1, 0, types.Hash{})
	if r := e.ProductionRefused(view); r != "already_voted_view" {
		t.Fatalf("unknown block in a voted view: %q, want already_voted_view", r)
	}
	if r := e.ProductionRefusedForBlock(view, h2); r != "already_voted_view" {
		t.Fatalf("second block in a voted view: %q, want already_voted_view", r)
	}
	if r := e.ProductionRefusedForBlock(view, h1); r != "" {
		t.Fatalf("the voted block itself refused: %q", r)
	}
	if r := e.ProductionRefused(view + 1); r != "" {
		t.Fatalf("next view refused: %q", r)
	}
	plain, _ := newTestEngine(t, setup, 0)
	plain.RestoreVoteCommitments(view, h1, 0, types.Hash{})
	if r := plain.ProductionRefusedForBlock(view, h2); r != "" {
		t.Fatalf("non-profile-1 engine refused production: %q", r)
	}
}

// The propose path after a restart into view v with a journalled proposal
// of h1: a sealed h2 for v is not proposed; h1 is.
func TestP1NoSecondProposalInRestoredView(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	h1, h2 := types.Hash{0xC1}, types.Hash{0xC2}
	e, out := p1LeaderAt(t, setup, view, 1)
	e.RestoreVoteCommitments(view, h1, 0, types.Hash{})
	e.noteProfile1HeaderView(h1, view)
	e.noteProfile1HeaderView(h2, view)

	before := productionRefusedCount("already_voted_view", "propose")
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h2}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p != nil {
		t.Fatalf("proposed a second block %x in view %d after committing to %x", p.BlockHash[:2], view, h1[:2])
	}
	if productionRefusedCount("already_voted_view", "propose")-before != 1 {
		t.Fatal("propose refusal not counted")
	}
	if voted, _ := e.roundState.VotedHashInView(view); voted != h1 {
		t.Fatalf("vote record moved to %x", voted[:2])
	}

	// The committed block itself is still proposed (same signature, no
	// equivocation).
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h1}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != h1 || p.View != view {
		t.Fatalf("the committed block was not proposed: %+v", p)
	}
}

// A fresh view proposes as before.
func TestP1ProposalInFreshViewUnaffected(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, out := p1LeaderAt(t, setup, view, 1)
	e.RestoreVoteCommitments(view-1, types.Hash{0xC0}, 0, types.Hash{}) // an older view
	own := types.Hash{0xC3}
	e.noteProfile1HeaderView(own, view)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: own}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != own {
		t.Fatalf("own block for a fresh view not proposed: %+v", p)
	}
	if voted, ok := e.roundState.VotedHashInView(view); !ok || voted != own {
		t.Fatal("proposal not recorded as the Round-1 commitment")
	}
}

// The propose-path check also holds off profile 1: a node never signs a
// second block in a view it holds a vote in.
func TestProposeRefusesOtherBlockInVotedView(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	probe, _ := newTestEngine(t, setup, 0)
	leader := int(probe.LeaderForView(view, setup.vs))
	e, out := newTestEngine(t, setup, leader)
	e.mu.Lock()
	if err := e.advanceToView(view); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	drainOutputs(out)
	h1, h2 := types.Hash{0xD1}, types.Hash{0xD2}
	e.RestoreVoteCommitments(view, h1, 0, types.Hash{})

	before := productionRefusedCount("voted_other_block", "propose")
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h2}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p != nil {
		t.Fatalf("proposed %x in a view voted for %x", p.BlockHash[:2], h1[:2])
	}
	if productionRefusedCount("voted_other_block", "propose")-before != 1 {
		t.Fatal("refusal not counted")
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h1}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != h1 {
		t.Fatalf("the voted block was not proposed: %+v", p)
	}
}

// Seal and push: after the restore of a proposal of block A in view v, a
// different block B for v is neither sealed nor pushed; A is sealed again
// (deterministic) and pushed.
func TestP1SealAndPushRefusedForSecondBlockInVotedView(t *testing.T) {
	f := newP1Fixture(t)
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	const view = 3
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	parent := f.chainOf(1)[1]

	results := make(chan block.IBlock, 2)
	stop := make(chan struct{})
	hdrA := f.child(parent, view, nil)
	if err := f.hs.Seal(f.chain, block.NewBlock(hdrA, nil), results, stop); err != nil {
		t.Fatal(err)
	}
	sealedA := <-results
	e.RestoreVoteCommitments(view, sealedA.Hash(), 0, types.Hash{})

	hdrB := f.child(parent, view, nil)
	hdrB.Time++
	before := productionRefusedCount("already_voted_view", "seal")
	if err := f.hs.Seal(f.chain, block.NewBlock(hdrB, nil), results, stop); err == nil {
		t.Fatal("sealed a second block for a view already committed to another")
	}
	if productionRefusedCount("already_voted_view", "seal")-before != 1 {
		t.Fatal("seal refusal not counted")
	}
	if !f.hs.SealedPushRefused(f.sealBy(hdrB, f.leader(view))) {
		t.Fatal("a second block for a voted view not refused at push")
	}

	if err := f.hs.Seal(f.chain, block.NewBlock(f.child(parent, view, nil), nil), results, stop); err != nil {
		t.Fatalf("the committed block not sealed again: %v", err)
	}
	if again := <-results; again.Hash() != sealedA.Hash() {
		t.Fatalf("re-seal of the same block gave %x, want %x", again.Hash(), sealedA.Hash())
	}
	if f.hs.SealedPushRefused(sealedA.Header()) {
		t.Fatal("re-push of the committed block refused")
	}
	if f.hs.SealedPushRefused(f.child(parent, view+1, nil)) {
		t.Fatal("next view refused at push")
	}
}

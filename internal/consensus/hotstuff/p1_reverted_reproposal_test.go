// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A block this voter imported (A, header view v) is reverted on the
// execution side by a branch switch, then re-proposed with the same hash by
// the same leader in a later view (tenure 1: leader(v+n) == leader(v)).
//
// The re-proposal of a view-5 block in view 9 is outside the proposer's
// tenure window, so under AM38 item 6 only a misbehaving or legacy leader
// sends it. On the receive side it still passes the leader-match vote rule,
// because leader(5) == leader(9).
//
// The unwind commits, then the blockchain's unwind hook reports A as
// reverted and the engine drops A's import marks (v1.4 item 1,
// DropUnwoundImports). The block header and body stay in the store, so this
// is hygiene rather than safety, but AM35 asks for a durable local write
// before the CommitVote: after the notice the CommitVote for the re-proposed
// A waits for a new durable import -- the early executed notice is not
// enough -- and is cast exactly once after it.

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
	if n := p1Votes(out, MsgVote); n != 0 {
		t.Fatalf("view %d: %d Round-1 votes before A executed, want 0", v1, n)
	}
	p1Executed(t, e, a, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("view %d: %d Round-1 votes, want 1", v1, n)
	}
	drainOutputs(out)

	// A is reverted on the execution side; the unwind notice drops its
	// import marks. The fleet moves on to view 9, whose leader re-proposes A
	// with the same hash.
	if n := e.DropUnwoundImports([]types.Hash{a}); n != 1 {
		t.Fatalf("unwind notice dropped %d marks, want 1", n)
	}
	e.mu.Lock()
	if err := e.advanceToView(v2); err != nil {
		t.Fatal(err)
	}
	stale := e.importedBlocks[a] || e.notDurable[a]
	e.mu.Unlock()
	if stale {
		t.Fatal("A is still marked imported after the unwind notice")
	}
	drainOutputs(out)
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v2, a, justify, leader)); err != nil {
		t.Fatal(err)
	}
	// Round-1 execution gate: the check survives the unwind, but A is no
	// longer executed here, so no Round-1 vote until it is re-executed.
	if n := p1Votes(out, MsgVote); n != 0 {
		t.Fatalf("view %d: %d Round-1 votes for the reverted A before its re-execution, want 0", v2, n)
	}
	// The early executed notice of the re-execution releases R1 (no stall).
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: a, ParentHash: parent, PrePersist: true, Executed: true}); err != nil {
		t.Fatal(err)
	}
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("view %d: %d Round-1 votes for the re-proposed A, want 1 (no stall)", v2, n)
	}

	// The PrepareQC for A in view 9: the early notice is not durable, so
	// no CommitVote yet (AM35).
	pqc := p1VoteQC(t, setup, p1TestIdentity, v2, a)
	if err := p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: v2, BlockHash: a, QC: pqc}); err != nil {
		t.Fatal(err)
	}
	if n := p1Votes(out, MsgCommitVote); n != 0 {
		t.Fatalf("view %d: %d CommitVotes for A on the early notice, want 0 (AM35)", v2, n)
	}
	// The durable re-import releases it, exactly once.
	p1Event(t, e, EventBlockImported, a, parent)
	if n := p1Votes(out, MsgCommitVote); n != 1 {
		t.Fatalf("view %d: %d CommitVotes for A after the durable re-import, want 1", v2, n)
	}
	p1Event(t, e, EventBlockImported, a, parent)
	if n := p1Votes(out, MsgCommitVote); n != 0 {
		t.Fatalf("view %d: %d further CommitVotes for A on a repeated notice, want 0", v2, n)
	}
}

// The unwind notice is a no-op outside profile 1. On profile 1 it takes
// the engine's committed block like any other: its state is gone.
func TestDropUnwoundImportsScope(t *testing.T) {
	setup := newTestSetup(t, 4)
	a := types.Hash{0xA1}

	legacy, _ := newTestEngine(t, setup, 0)
	legacy.mu.Lock()
	legacy.rememberImported(a, types.Hash{})
	legacy.mu.Unlock()
	if n := legacy.DropUnwoundImports([]types.Hash{a}); n != 0 || !legacy.importedBlocks[a] {
		t.Fatalf("legacy engine dropped %d marks (imported=%v), want a no-op", n, legacy.importedBlocks[a])
	}

	e, _ := newP1Engine(t, setup, 0)
	committed := types.Hash{0xC0}
	e.mu.Lock()
	e.rememberImported(a, types.Hash{})
	e.rememberImported(committed, types.Hash{})
	e.roundState.Commit(QuorumCertificate{View: 3, BlockHash: committed})
	e.mu.Unlock()
	if n := e.DropUnwoundImports([]types.Hash{committed, a, {0xEE}}); n != 2 {
		t.Fatalf("dropped %d marks, want 2", n)
	}
	if e.importedBlocks[a] || e.importedBlocks[committed] {
		t.Fatalf("after the notice: A imported=%v, committed imported=%v", e.importedBlocks[a], e.importedBlocks[committed])
	}
	for _, h := range e.importedFIFO {
		if h == a || h == committed {
			t.Fatal("a reverted block left in importedFIFO")
		}
	}
}

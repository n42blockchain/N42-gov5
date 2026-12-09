// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile 1, own proposals only (B1, B2, B3, E6, AM38 item 6 clarification):
// a leader proposes only a block it built and sealed itself, in this view or
// an earlier view of its tenure (leader(header.view) == leader(view)).
// Regression for the stk1 B1 leg, where peers re-proposed an abstaining
// node's pushed blocks.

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

	// Another leader's block (tenure 1: view-1 is led by another member),
	// and a block never sealed here.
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

	p1NoteOwnSeal(e, own, view) // Seal records the leader's own block
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: own}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != own || p.View != view {
		t.Fatalf("own block for the view not proposed: %+v", p)
	}
}

// p1LeaderAt is a profile-1 engine leading view under tenure.
func p1LeaderAt(t *testing.T, setup *testSetup, view ViewNumber, tenure uint64) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	leader := int(LeaderForViewWithTenure(view, setup.vs, tenure))
	e, out := newP1Engine(t, setup, leader)
	e.leaderTenure = tenure
	e.mu.Lock()
	if err := e.advanceToView(view); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	drainOutputs(out)
	return e, out
}

// p1VoterVerdict delivers view's proposal of block (header view headerView,
// justified at justifyView, signed by the view's leader) to a non-leader
// voter and returns its Round-1 votes and not_proposer_block refusals.
func p1VoterVerdict(t *testing.T, setup *testSetup, tenure uint64, view, justifyView, headerView ViewNumber, block types.Hash) (int, uint64) {
	t.Helper()
	parent := types.Hash{0xB0}
	leader := int(LeaderForViewWithTenure(view, setup.vs, tenure))
	voterIdx := (leader + 1) % int(setup.vs.Len())
	v, out := newP1Engine(t, setup, voterIdx)
	v.leaderTenure = tenure
	v.mu.Lock()
	if err := v.advanceToView(view); err != nil {
		t.Fatal(err)
	}
	v.mu.Unlock()
	drainOutputs(out)
	justify := p1VoteQC(t, setup, p1TestIdentity, justifyView, parent)
	if err := p1Deliver(v, MsgProposal, p1Proposal(setup, p1TestIdentity, view, block, justify, leader)); err != nil {
		t.Fatal(err)
	}
	before := metricVoteRefused("not_proposer_block", "prepare").Get()
	v.noteProfile1HeaderView(block, headerView) // the vote-time header check
	p1Event(t, v, EventBlockImported, parent, types.Hash{})
	p1Executed(t, v, block, parent) // executed locally
	p1Event(t, v, EventBlockChecked, block, parent)
	return p1Votes(out, MsgVote), metricVoteRefused("not_proposer_block", "prepare").Get() - before
}

// Tenure 2: the leader of views 4-5 sealed B in view 4, its view-4 proposal
// timed out, and in view 5 it re-proposes B. The leader sends it, and the
// voters accept it: B was built and sealed by the proposer itself.
func TestP1LeaderReproposesOwnEarlierTenureBlock(t *testing.T) {
	const (
		tenure     uint64     = 2
		view       ViewNumber = 5
		headerView ViewNumber = 4
	)
	setup := newTestSetup(t, 4)
	e, out := p1LeaderAt(t, setup, view, tenure)
	if !e.LeadsView(headerView) {
		t.Fatal("test setup: the leader of view 5 does not lead view 4")
	}
	own := types.Hash{0xC4}
	p1NoteOwnSeal(e, own, headerView) // Seal recorded it in view 4
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: own}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != own || p.View != view {
		t.Fatalf("own view-%d block not re-proposed in view %d: %+v", headerView, view, p)
	}
	if votes, refused := p1VoterVerdict(t, setup, tenure, view, 2, headerView, own); votes != 1 || refused != 0 {
		t.Fatalf("voter: %d votes, %d not_proposer_block refusals; want 1, 0", votes, refused)
	}
}

// A proposal carrying a block another member sealed (in range, header view
// led by someone else) is never sent by an honest leader and is refused by
// every voter as not_proposer_block.
func TestP1ProposalOfAnotherMembersBlockRefused(t *testing.T) {
	const (
		tenure     uint64     = 2
		view       ViewNumber = 5
		headerView ViewNumber = 3 // led by the previous tenure's leader
	)
	setup := newTestSetup(t, 4)
	e, out := p1LeaderAt(t, setup, view, tenure)
	if e.LeadsView(headerView) {
		t.Fatal("test setup: the leader of view 5 leads view 3")
	}
	foreign := types.Hash{0xC3}
	e.noteProfile1HeaderView(foreign, headerView)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: foreign}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p != nil {
		t.Fatalf("leader proposed another member's block %x", p.BlockHash[:2])
	}
	if votes, refused := p1VoterVerdict(t, setup, tenure, view, 2, headerView, foreign); votes != 0 || refused != 1 {
		t.Fatalf("voter: %d votes, %d not_proposer_block refusals; want 0, 1", votes, refused)
	}
}

// Tenure 1: every view has its own leader, so an older-view block is never
// the proposer's own and is refused.
func TestP1Tenure1OlderViewBlockRefused(t *testing.T) {
	const view ViewNumber = 5
	setup := newTestSetup(t, 4)
	if votes, refused := p1VoterVerdict(t, setup, 1, view, 2, view-1, types.Hash{0xC5}); votes != 0 || refused != 1 {
		t.Fatalf("voter: %d votes, %d not_proposer_block refusals; want 0, 1", votes, refused)
	}
	if votes, refused := p1VoterVerdict(t, setup, 1, view, 2, view, types.Hash{0xC6}); votes != 1 || refused != 0 {
		t.Fatalf("fresh block: %d votes, %d refusals; want 1, 0", votes, refused)
	}
}

// p1NoteOwnSeal records what Seal records for this leader's own block: its
// header view and its parent, the LockedQC block (the genesis block under
// the genesis QC). onBlockReady refuses an own block with no known parent.
func p1NoteOwnSeal(e *ConsensusEngine, block types.Hash, view ViewNumber) {
	e.noteProfile1Header(block, view, p1OwnParent(e))
}

// p1OwnParent is the parent a block this leader builds now has: the
// LockedQC block, or the genesis block under the genesis QC.
func p1OwnParent(e *ConsensusEngine) types.Hash {
	parent := e.LockedQC().BlockHash
	if parent == (types.Hash{}) && e.h2V4Identity != nil {
		parent = e.h2V4Identity.GenesisHash
	}
	return parent
}

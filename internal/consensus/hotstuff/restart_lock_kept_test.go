// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// memberVotes hands e the proposal of block h on parent in view v, with the block
// itself, and returns the number of Round-1 votes.
func memberVotes(t *testing.T, setup *testSetup, e *ConsensusEngine, out chan EngineOutput, v ViewNumber, h, parent types.Hash, justify QuorumCertificate) int {
	t.Helper()
	if e.CurrentView() < v {
		e.mu.Lock()
		err := e.advanceToView(v)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	drainOutputs(out)
	_ = p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, h, justify, int(e.LeaderForView(v, setup.vs))))
	e.noteProfile1HeaderView(h, v)
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Executed(t, e, h, parent)
	p1Event(t, e, EventBlockChecked, h, parent)
	return p1Votes(out, MsgVote)
}

// followerViews returns n views from v on that member 0 does not lead.
func followerViews(t *testing.T, setup *testSetup, v ViewNumber, n int) (views []ViewNumber) {
	t.Helper()
	probe, _ := newP1Engine(t, setup, 0)
	for ; len(views) < n; v++ {
		if probe.LeaderForView(v, setup.vs) != 0 {
			views = append(views, v)
		}
	}
	return views
}

// A member casts its commit vote for X, with block and lock on disk. Then it takes
// a verified PrepareQC of a later view whose block it does not have, and crashes.
// The lock of its last commit vote is still there after the restart: a block beside
// X gets no vote, neither before nor after the later block comes.
func TestTheLockOfTheLastCommitVoteOutlivesACrash(t *testing.T) {
	setup := newTestSetup(t, 4)
	views := followerViews(t, setup, 200, 4)
	b1, x, later := types.Hash{0xA1}, types.Hash{0xA2}, types.Hash{0xA3}
	c1 := p1CommitQC(t, setup, p1TestIdentity, 100, b1)

	s, e := restartedMember(t, setup, &ConsensusState{View: views[0], LockedQC: c1, LastCommittedQC: c1}, &lineageProducer{onChain: true})
	out := make(chan EngineOutput, 256)
	e.mu.Lock()
	e.outputCh = out
	e.mu.Unlock()
	if n := memberVotes(t, setup, e, out, views[0], x, b1, c1); n != 1 {
		t.Fatalf("precondition: %d votes for X", n)
	}
	_ = p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: views[0], BlockHash: x, QC: p1VoteQC(t, setup, p1TestIdentity, views[0], x)})
	if n := p1Votes(out, MsgCommitVote); n != 1 {
		t.Fatalf("precondition: %d commit votes for X", n)
	}
	higher := p1VoteQC(t, setup, p1TestIdentity, views[1], later)
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: higher.View, QC: &higher}); err != nil {
		t.Fatal(err)
	}
	if lock := e.LockedQC(); lock.BlockHash != later {
		t.Fatalf("precondition: lock %d in memory", lock.View)
	}
	s.persistState() // as the running node does; then it crashes

	r, f, out := e7aService(t, setup, s)
	f.EnableH2V4(p1TestIdentity)
	f.SetProfile1(setup.vs)
	if err := r.recoverState(); err != nil {
		t.Fatal(err)
	}
	if lock := f.LockedQC(); lock.View != views[0] || lock.BlockHash != x {
		t.Fatalf("restarted with lock %d %x, want that of the commit vote %d %x", lock.View, lock.BlockHash[:2], views[0], x[:2])
	}
	if n := memberVotes(t, setup, f, out, views[2], types.Hash{0xB2}, b1, c1); n != 0 {
		t.Fatal("a block beside X got a vote")
	}
	p1Executed(t, f, later, x)
	if n := memberVotes(t, setup, f, out, views[3], types.Hash{0xB3}, b1, c1); n != 0 {
		t.Fatal("a block beside X got a vote after the later block came")
	}
	next := followerViews(t, setup, views[3]+1, 1)[0]
	if n := memberVotes(t, setup, f, out, next, types.Hash{0xA4}, later, higher); n != 1 {
		t.Fatalf("%d votes on X's chain, want 1", n)
	}
}

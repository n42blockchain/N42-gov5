// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// v1.3.1 G1: on profile 1 the leader's own CommitVote passes the same
// Round-2 gate as a follower's (imported AND durable).

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// v131LeaderWithPrepareQC is a profile-1 leader of view that proposed its
// own block (never written: no import event) and collected a Round-1
// quorum, so it formed the PrepareQC.
func v131LeaderWithPrepareQC(t *testing.T, setup *testSetup, view ViewNumber, block types.Hash) (*ConsensusEngine, chan EngineOutput, *recordingJournal) {
	t.Helper()
	e, out := p1LeaderAt(t, setup, view, 1)
	j := &recordingJournal{}
	e.SetVoteJournal(j)
	e.noteProfile1HeaderView(block, view) // Seal records the leader's own block
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: block}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != block {
		t.Fatalf("own block not proposed: %+v", p)
	}
	sent := 0
	for i := 0; i < int(setup.vs.Len()) && e.prepareQC == nil; i++ {
		if ValidatorIndex(i) == e.myIndex {
			continue
		}
		v := &Vote{View: view, BlockHash: block, Voter: ValidatorIndex(i),
			Signature: setup.keys[i].Sign(e.voteSigningMessage(view, block)).Marshal()}
		if err := p1Deliver(e, MsgVote, v); err != nil {
			t.Fatal(err)
		}
		sent++
	}
	if e.prepareQC == nil {
		t.Fatalf("no PrepareQC after %d votes", sent)
	}
	return e, out, j
}

func v131CommitJournalled(j *recordingJournal, view ViewNumber) int {
	n := 0
	for _, st := range j.states {
		if st.LastCommitVotedView == view {
			n++
		}
	}
	return n
}

func v131SelfCommitVotes(e *ConsensusEngine) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.commitCollector == nil {
		return 0
	}
	return e.commitCollector.VoteCount()
}

// The leader's block write failed (ErrStaleSeal): no durable import event
// arrives. The PrepareQC still goes out, but no self CommitVote is signed,
// journalled or counted until the durable import; then exactly one.
func TestV131LeaderCommitVoteWaitsForDurableImport(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	block, parent := types.Hash{0x61}, types.Hash{0x60}
	e, out, j := v131LeaderWithPrepareQC(t, setup, view, block)

	outs := drainOutputs(out)
	if n := countOutputs(outs, OutputBroadcast, MsgPrepareQC); n != 1 {
		t.Fatalf("PrepareQC broadcasts %d, want 1", n)
	}
	if n := v131SelfCommitVotes(e); n != 0 {
		t.Fatalf("leader counted %d commit votes for a block it does not hold", n)
	}
	if n := v131CommitJournalled(j, view); n != 0 {
		t.Fatalf("leader journalled %d commit votes for a block it does not hold", n)
	}
	if e.roundState.HasCommitVotedInView(view) {
		t.Fatal("leader recorded a commit vote for a block it does not hold")
	}

	// The early executed notice is not durability.
	am35EarlyImport(t, e, block, parent)
	if n := v131SelfCommitVotes(e); n != 0 {
		t.Fatalf("commit vote on the early notice: %d", n)
	}

	p1Event(t, e, EventBlockImported, block, parent) // durable
	if n := v131SelfCommitVotes(e); n != 1 {
		t.Fatalf("after the durable import: %d self commit votes, want 1", n)
	}
	if n := v131CommitJournalled(j, view); n != 1 {
		t.Fatalf("after the durable import: %d commit journals, want 1", n)
	}
	// A repeated notice casts nothing more.
	p1Event(t, e, EventBlockImported, block, parent)
	if n := v131CommitJournalled(j, view); n != 1 {
		t.Fatalf("repeat import journalled again: %d", n)
	}
	if n := v131SelfCommitVotes(e); n != 1 {
		t.Fatalf("repeat import: %d self commit votes, want 1", n)
	}
}

// A leader that already holds its block durably votes at once (no change
// on the ordinary path).
func TestV131LeaderCommitVoteImmediateWhenDurable(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	block, parent := types.Hash{0x62}, types.Hash{0x60}
	e, out := p1LeaderAt(t, setup, view, 1)
	p1Event(t, e, EventBlockImported, block, parent) // NotifyBlockPersisted
	e.noteProfile1HeaderView(block, view)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: block}); err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	for i := 0; i < int(setup.vs.Len()) && e.prepareQC == nil; i++ {
		if ValidatorIndex(i) == e.myIndex {
			continue
		}
		v := &Vote{View: view, BlockHash: block, Voter: ValidatorIndex(i),
			Signature: setup.keys[i].Sign(e.voteSigningMessage(view, block)).Marshal()}
		if err := p1Deliver(e, MsgVote, v); err != nil {
			t.Fatal(err)
		}
	}
	if n := v131SelfCommitVotes(e); n != 1 {
		t.Fatalf("durable leader block: %d self commit votes, want 1", n)
	}
}

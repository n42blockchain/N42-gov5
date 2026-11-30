// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// v131FollowerHeld is a profile-1 follower holding its CommitVote for a
// PrepareQC whose block it has not imported yet.
func v131FollowerHeld(t *testing.T, setup *testSetup, block types.Hash) (*ConsensusEngine, chan EngineOutput, ViewNumber) {
	t.Helper()
	e, out, v := v131FollowerAt(t, setup, 3)
	pqc := &PrepareQCMsg{View: v, BlockHash: block, QC: p1VoteQC(t, setup, p1TestIdentity, v, block)}
	if err := p1Deliver(e, MsgPrepareQC, pqc); err != nil {
		t.Fatal(err)
	}
	if e.pendingCommitQC == nil {
		t.Fatal("PrepareQC not held")
	}
	drainOutputs(out)
	return e, out, v
}

// v1.3.1c: a journal failure when the held CommitVote is released restores
// the hold; the next import notice retries and the vote goes out once.
func TestV131FollowerHoldJournalFailureRetries(t *testing.T) {
	setup := newTestSetup(t, 4)
	block, parent := types.Hash{0xB1}, types.Hash{0xB0}
	e, out, v := v131FollowerHeld(t, setup, block)
	j := &v131FlakyCommitJournal{failCommit: 1}
	e.SetVoteJournal(j)
	p1Event(t, e, EventBlockImported, block, parent) // durable, journal fails
	if n := p1Votes(out, MsgCommitVote); n != 0 {
		t.Fatalf("commit vote despite the journal failure: %d", n)
	}
	if e.pendingCommitQC == nil {
		t.Fatal("hold lost on the journal failure")
	}
	p1Event(t, e, EventBlockImported, block, parent) // retry
	if n := p1Votes(out, MsgCommitVote); n != 1 {
		t.Fatalf("after the retry: %d commit votes, want 1", n)
	}
	if n := v131CommitJournalled(&j.recordingJournal, v); n != 1 {
		t.Fatalf("commit journals %d, want 1", n)
	}
}

// v1.3.1c guard: once the retry succeeded, further notices cast nothing.
func TestV131FollowerHoldRetryCastsOnce(t *testing.T) {
	setup := newTestSetup(t, 4)
	block, parent := types.Hash{0xB2}, types.Hash{0xB0}
	e, out, v := v131FollowerHeld(t, setup, block)
	j := &v131FlakyCommitJournal{failCommit: 1}
	e.SetVoteJournal(j)
	total := 0
	for i := 0; i < 4; i++ {
		p1Event(t, e, EventBlockImported, block, parent)
		total += p1Votes(out, MsgCommitVote)
	}
	if total != 1 {
		t.Fatalf("commit votes over four notices: %d, want 1", total)
	}
	if e.pendingCommitQC != nil {
		t.Fatal("hold left after the vote was cast")
	}
	if n := v131CommitJournalled(&j.recordingJournal, v); n != 1 {
		t.Fatalf("commit journals %d, want 1", n)
	}
}

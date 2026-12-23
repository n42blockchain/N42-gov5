// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The leader's PrepareQC step: output failure, journal failure, and the E7a
// withholding after its own Timeout.

package hotstuff

import (
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

type switchJournal struct {
	fail  bool
	calls int
}

func (j *switchJournal) JournalVote(*ConsensusState) error {
	j.calls++
	if j.fail {
		return errors.New("journal down")
	}
	return nil
}

// leaderWithProposal is the leader of view with its proposal out, so only
// the followers' Round-1 votes are missing.
func leaderWithProposal(t *testing.T, twoPhase bool, j VoteJournal) (*ConsensusEngine, chan EngineOutput, *testSetup, ViewNumber, types.Hash) {
	t.Helper()
	setup := newTestSetup(t, 4)
	const view = ViewNumber(5)
	block := types.Hash{0xA6, 0x01}
	leader := int(LeaderForView(view, setup.vs))
	e, out := newTestEngine(t, setup, leader)
	e.SetTwoPhaseVote(twoPhase)
	e.SetVoteJournal(j)
	e.mu.Lock()
	err := e.advanceToView(view)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: block}); err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	return e, out, setup, view, block
}

func followerVote(e *ConsensusEngine, setup *testSetup, i int, view ViewNumber, block types.Hash) error {
	v := &Vote{View: view, BlockHash: block, Voter: ValidatorIndex(i),
		Signature: setup.keys[i].Sign(e.voteSigningMessage(view, block)).Marshal()}
	return p1Deliver(e, MsgVote, v)
}

func followers(e *ConsensusEngine, setup *testSetup) []int {
	var r []int
	for i := 0; i < int(setup.vs.Len()); i++ {
		if ValidatorIndex(i) != e.myIndex {
			r = append(r, i)
		}
	}
	return r
}

// The refused self CommitVote branch: when the PrepareQC broadcast fails
// (output channel full) the latch is released and a later vote rebuilds and
// re-sends the PrepareQC.
func TestLeaderRefusedBranchBroadcastFailureRebuildsPrepareQC(t *testing.T) {
	e, out, setup, view, block := leaderWithProposal(t, false, &recordingJournal{})
	e.RestoreVoteCommitments(view, block, view+1, types.Hash{0xA6, 0x02}) // AM48 5a refuses the self CommitVote
	for len(out) < cap(out) {
		out <- EngineOutput{}
	}
	fs := followers(e, setup)
	failedAt := -1
	for k, i := range fs {
		if err := followerVote(e, setup, i, view, block); err != nil {
			failedAt = k
			break
		}
	}
	if failedAt < 0 {
		t.Fatal("premise: the PrepareQC broadcast did not fail")
	}
	e.mu.Lock()
	latched := e.prepareQC != nil
	e.mu.Unlock()
	if latched {
		t.Fatal("PrepareQC latch kept after a failed broadcast")
	}
	drainOutputs(out)
	for _, i := range fs[failedAt+1:] {
		if err := followerVote(e, setup, i, view, block); err != nil {
			t.Fatal(err)
		}
	}
	if len(fs[failedAt+1:]) == 0 {
		// Quorum came with the last vote: a re-delivery retries the step.
		_ = followerVote(e, setup, fs[failedAt], view, block)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgPrepareQC); n != 1 {
		t.Fatalf("PrepareQC re-broadcasts %d, want 1", n)
	}
}

// A failing journal write for the leader's self CommitVote: nothing leaves
// (no PrepareQC, no CommitVote) and nothing is counted.
func TestLeaderJournalFailureBroadcastsNoPrepareQC(t *testing.T) {
	for _, twoPhase := range []bool{false, true} {
		j := &switchJournal{}
		e, out, setup, view, block := leaderWithProposal(t, twoPhase, j)
		j.fail = true
		for _, i := range followers(e, setup) {
			_ = followerVote(e, setup, i, view, block)
		}
		got := drainOutputs(out)
		if n := countOutputs(got, OutputBroadcast, MsgPrepareQC); n != 0 {
			t.Fatalf("twoPhase=%v: %d PrepareQC broadcasts after a failed journal write", twoPhase, n)
		}
		if n := countOutputs(got, OutputBroadcast, MsgCommitVote)+countOutputs(got, OutputSendToValidator, MsgCommitVote); n != 0 {
			t.Fatalf("twoPhase=%v: %d CommitVotes after a failed journal write", twoPhase, n)
		}
		e.mu.Lock()
		if e.commitCollector != nil && e.commitCollector.VoteCount() != 0 {
			t.Errorf("twoPhase=%v: self CommitVote counted", twoPhase)
		}
		e.mu.Unlock()
	}
}

// E7a pin: after its own Timeout(view) the leader neither self-votes nor
// broadcasts PrepareQC(view).
func TestLeaderAfterTimeoutWithholdsPrepareQC(t *testing.T) {
	e, out, setup, view, block := leaderWithProposal(t, false, &recordingJournal{})
	if err := e.TimeoutViewNow(view); err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	for _, i := range followers(e, setup) {
		_ = followerVote(e, setup, i, view, block)
	}
	got := drainOutputs(out)
	if countOutputs(got, OutputBroadcast, MsgPrepareQC) != 0 || countOutputs(got, OutputBroadcast, MsgCommitVote)+countOutputs(got, OutputSendToValidator, MsgCommitVote) != 0 {
		t.Fatalf("leader formed a certificate or voted after its Timeout: %+v", got)
	}
}

// E7a pin on the HELD path (two-phase, profile 1, block not attested): the
// PrepareQC would be broadcast before any journal write, so the early return
// in tryFormPrepareQC is the only guard. After its own Timeout the leader
// withholds it; without a Timeout the same setup broadcasts it.
func TestLeaderHeldPathAfterTimeoutWithholdsPrepareQC(t *testing.T) {
	for _, timedOut := range []bool{false, true} {
		setup := newTestSetup(t, 4)
		const view = ViewNumber(5)
		block := types.Hash{0xA6, 0x03}
		e, out := p1LeaderAt(t, setup, view, 1)
		e.SetTwoPhaseVote(true)
		e.SetVoteJournal(&recordingJournal{})
		p1NoteOwnSeal(e, block, view)
		if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: block}); err != nil {
			t.Fatal(err)
		}
		drainOutputs(out)
		if timedOut {
			if err := e.TimeoutViewNow(view); err != nil {
				t.Fatal(err)
			}
			drainOutputs(out)
		}
		for _, i := range followers(e, setup) {
			_ = followerVote(e, setup, i, view, block)
		}
		n := countOutputs(drainOutputs(out), OutputBroadcast, MsgPrepareQC)
		if want := map[bool]int{false: 1, true: 0}[timedOut]; n != want {
			t.Fatalf("timedOut=%v: %d PrepareQC broadcasts, want %d", timedOut, n, want)
		}
	}
}

// Unheld success path: the journal write succeeds, then the PrepareQC
// broadcast fails (output channel full). The latch is released and the next
// vote rebuilds and re-sends the PrepareQC.
func TestLeaderUnheldBroadcastFailureRebuildsPrepareQC(t *testing.T) {
	e, out, setup, view, block := leaderWithProposal(t, false, &recordingJournal{})
	for len(out) < cap(out) {
		out <- EngineOutput{}
	}
	fs := followers(e, setup)
	failedAt := -1
	for k, i := range fs {
		if err := followerVote(e, setup, i, view, block); err != nil {
			failedAt = k
			break
		}
	}
	if failedAt < 0 {
		t.Fatal("premise: the PrepareQC broadcast did not fail")
	}
	e.mu.Lock()
	latched := e.prepareQC != nil
	e.mu.Unlock()
	if latched {
		t.Fatal("PrepareQC latch kept after a failed broadcast")
	}
	drainOutputs(out)
	for _, i := range fs[failedAt+1:] {
		if err := followerVote(e, setup, i, view, block); err != nil {
			t.Fatal(err)
		}
	}
	if len(fs[failedAt+1:]) == 0 {
		_ = followerVote(e, setup, fs[failedAt], view, block)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgPrepareQC); n != 1 {
		t.Fatalf("PrepareQC re-broadcasts %d, want 1", n)
	}
}

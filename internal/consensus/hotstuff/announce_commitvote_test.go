// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// announceViewLocked after a CommitVote with no Round-1 vote in the view
// (two-phase mode, AM48 5a): no Timeout, no vote, the view timer armed.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// announceCase builds a two-phase follower at view v with a standing,
// imported proposal for v, after setup(e) has set its vote state.
func announceCase(t *testing.T, setup *testSetup, setupFn func(e *ConsensusEngine, v ViewNumber)) (*ConsensusEngine, chan EngineOutput, ViewNumber) {
	t.Helper()
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	e.SetTwoPhaseVote(true)
	e.mu.Lock()
	setupFn(e, v)
	e.mu.Unlock()
	e7aPropose(t, e, setup, v, types.Hash{0x71}, true)
	drainOutputs(out)
	return e, out, v
}

// announce runs the announcement with the timer pushed far out first, and
// reports whether it re-armed the timer.
func announce(t *testing.T, e *ConsensusEngine, v ViewNumber) (sent, rearmed bool) {
	t.Helper()
	e.mu.Lock()
	e.pacemaker.setDeadline(time.Now().Add(time.Hour))
	var err error
	sent, err = e.announceViewLocked(v, timeoutCauseCatchup)
	rearmed = e.pacemaker.Remaining() < time.Hour/2
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return sent, rearmed
}

func TestAnnounceAfterCommitVoteSendsNoTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := announceCase(t, setup, func(e *ConsensusEngine, v ViewNumber) {
		e.roundState.RecordCommitVoteHash(v, types.Hash{0x70})
	})
	if lvv, _, lcvv, _ := e.roundState.VoteCommitments(); lvv >= v || lcvv != v {
		t.Fatalf("premise: lvv %d lcvv %d, want lvv < %d = lcvv", lvv, lcvv, v)
	}
	sent, rearmed := announce(t, e, v)
	got := drainOutputs(out)
	if sent || findVote(got) != nil || countOutputs(got, OutputBroadcast, MsgTimeout) != 0 {
		t.Fatalf("sent %v, outputs %+v; want no Timeout and no vote", sent, got)
	}
	if !rearmed {
		t.Fatal("view timer not armed")
	}
	if e.roundState.TimedOutInView(v) {
		t.Fatal("timed out in the view")
	}
}

// Already voted: unchanged, no Timeout, timer armed.
func TestAnnounceAfterVoteUnchanged(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := announceCase(t, setup, func(e *ConsensusEngine, v ViewNumber) {
		e.roundState.RecordVote(v, types.Hash{0x70})
	})
	sent, rearmed := announce(t, e, v)
	if sent || !rearmed || countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout) != 0 {
		t.Fatalf("sent %v rearmed %v; want no Timeout, timer armed", sent, rearmed)
	}
}

// Nothing voted and no standing proposal that can be voted: Timeout at once.
func TestAnnounceNoVotePossibleTimesOut(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	e.SetTwoPhaseVote(true)
	sent, rearmed := announce(t, e, v)
	if !sent || !rearmed || countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout) != 1 {
		t.Fatalf("sent %v rearmed %v; want one Timeout", sent, rearmed)
	}
}

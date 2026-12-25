// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// AM36 item 5 on the proposer's side: a leader of view v whose lock is at
// w >= v does not propose: no proposal, no prepare vote journalled, voting
// not entered. With the lock below v (w = v-1) the same leader proposes.
// w = v comes from a future-view Timeout's high QC (handleFutureViewTimeout
// -> adoptTimeoutHighQC, raised in place). AM48 1.2 makes w > v unreachable
// through adoption (that Timeout enters w+1), so w > v is set directly: the
// guard stays as defence in depth.
func TestLegacyLeaderDoesNotProposeWithLockAtOrAboveView(t *testing.T) {
	for _, mode := range []string{"legacy", "legacy2p"} {
		for _, off := range []int{0, 2, -1} {
			leaderLockRow(t, mode, off)
		}
	}
}

// The same on Profile 1, for the leader's own block sealed in view v (so
// the AM38 item 6 own-block check would admit it with the lock at v-1).
// The lock check runs first and returns without a rebuild request: no
// OutputRebuild is emitted with the lock at or above the view (a fresh
// block could not be proposed in v either).
func TestProfile1LeaderDoesNotProposeWithLockAtOrAboveView(t *testing.T) {
	for _, off := range []int{0, 2, -1} {
		leaderLockRow(t, "p1", off)
	}
}

// leaderLockRow raises the lock of view v's leader to v+off with a
// future-view Timeout, then hands it a sealed block for v.
func leaderLockRow(t *testing.T, mode string, off int) {
	t.Helper()
	setup := newTestSetup(t, 4)
	const v ViewNumber = 5
	var (
		e       *ConsensusEngine
		out     chan EngineOutput
		voteMsg = SigningMessage
	)
	switch mode {
	case "p1":
		probe, _ := newP1Engine(t, setup, 0)
		e, out = newP1Engine(t, setup, int(probe.LeaderForView(v, setup.vs)))
		voteMsg = func(w ViewNumber, h types.Hash) []byte { return H2V4VoteSigningMessage(p1TestIdentity, w, h) }
	default:
		probe, _ := newTestEngine(t, setup, 0)
		e, out = newTestEngine(t, setup, int(probe.LeaderForView(v, setup.vs)))
		e.SetTwoPhaseVote(mode == "legacy2p")
	}
	leader := int(e.LeaderForView(v, setup.vs))
	journal := &pjRecorder{}
	e.SetVoteJournal(journal)
	e.mu.Lock()
	if err := e.advanceToView(v); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()
	drainOutputs(out)

	w := ViewNumber(int64(v) + int64(off))
	qcBlock := types.Hash{0x7A, byte(w)}
	hqc := p1QC(t, setup.keys, setup.vs, w, qcBlock, voteMsg(w, qcBlock), p1Quorum(setup)...)
	sender := (leader + 1) % 4
	tm := &TimeoutMessage{View: v + 1, HighQC: hqc, Sender: ValidatorIndex(sender),
		Signature: setup.keys[sender].Sign(e.timeoutSigningMessage(v + 1)).Marshal()}
	if off > 0 {
		e.mu.Lock()
		e.roundState.UpdateLockedQC(&hqc)
		e.mu.Unlock()
	} else {
		_ = p1Deliver(e, MsgTimeout, tm)
	}
	if got := e.LockedQC().View; got != w || e.CurrentView() != v {
		t.Fatalf("%s w=%d: setup lock %d view %d, want lock %d in view %d", mode, w, got, e.CurrentView(), w, v)
	}
	drainOutputs(out)
	journal.states = nil

	blk := types.Hash{0x7B, byte(w)}
	if mode == "p1" {
		p1NoteOwnSeal(e, blk, v) // Seal records the leader's own block
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: blk}); err != nil {
		t.Fatalf("%s w=%d: block ready: %v", mode, w, err)
	}
	outs := drainOutputs(out)
	proposed := countOutputs(outs, OutputBroadcast, MsgProposal) > 0
	rebuilds := 0
	for _, o := range outs {
		if o.Type == OutputRebuild {
			rebuilds++
		}
	}
	journalled := false
	for _, st := range journal.states {
		if st.LastVotedView == v {
			journalled = true
		}
	}
	voting := e.roundState.Phase() != PhaseWaitingForProposal
	if want := off < 0; proposed != want || journalled != want || voting != want {
		t.Fatalf("%s lock %d in view %d: proposed %v, prepare vote journalled %v, voting %v; want all %v",
			mode, w, v, proposed, journalled, voting, want)
	}
	if rebuilds != 0 {
		t.Fatalf("%s lock %d in view %d: %d rebuild requests, want none", mode, w, v, rebuilds)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// AM36 item 5 on the proposer's side: a leader of view v whose lock was
// raised to w >= v by a future-view Timeout's high QC (handleFutureViewTimeout
// -> adoptTimeoutHighQC, which does not move the view) does not propose:
// no proposal, no prepare vote journalled, voting not entered. With the
// lock below v (w = v-1) the same leader proposes.
func TestLegacyLeaderDoesNotProposeWithLockAtOrAboveView(t *testing.T) {
	for _, mode := range []string{"legacy", "legacy2p"} {
		for _, off := range []int{0, 2, -1} {
			setup := newTestSetup(t, 4)
			const v ViewNumber = 5
			probe, _ := newTestEngine(t, setup, 0)
			leader := int(probe.LeaderForView(v, setup.vs))
			e, out := newTestEngine(t, setup, leader)
			e.SetTwoPhaseVote(mode == "legacy2p")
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
			hqc := p1QC(t, setup.keys, setup.vs, w, qcBlock, SigningMessage(w, qcBlock), 0, 1, 2)
			sender := (leader + 1) % 4
			tm := &TimeoutMessage{View: v + 1, HighQC: hqc, Sender: ValidatorIndex(sender),
				Signature: setup.keys[sender].Sign(e.timeoutSigningMessage(v + 1)).Marshal()}
			_ = p1Deliver(e, MsgTimeout, tm)
			if got := e.LockedQC().View; got != w || e.CurrentView() != v {
				t.Fatalf("%s w=%d: setup lock %d view %d, want lock %d in view %d", mode, w, got, e.CurrentView(), w, v)
			}
			drainOutputs(out)
			journal.states = nil

			blk := types.Hash{0x7B, byte(w)}
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: blk}); err != nil {
				t.Fatalf("%s w=%d: block ready: %v", mode, w, err)
			}
			proposed := countOutputs(drainOutputs(out), OutputBroadcast, MsgProposal) > 0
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
		}
	}
}

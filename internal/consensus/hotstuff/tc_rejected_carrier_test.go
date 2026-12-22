// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Nothing is recorded from a rejected carrier: a vote, commit vote or
// timeout that fails its own checks (bad signature, non-member sender, no
// signature, view out of bounds) leaves the highest TC, the view and the
// journalled EntryTC as they were, even when the TC it carries is valid and
// would advance the view or be recorded. The same TC on a valid carrier
// still acts (liveness).

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// rcCarrier is a carrier of type kind for the node's view carrying tc,
// signed by member 1 and then broken by reason ("valid": not broken).
func rcCarrier(setup *testSetup, e *ConsensusEngine, kind, reason string, tc *TimeoutCertificate) ConsensusMsg {
	view, sender := ViewNumber(tcvAtView), ValidatorIndex(1)
	switch reason {
	case "view-max":
		view = MaxCertView
	case "view-zero":
		view = 0
	case "non-member":
		sender = 99
	}
	h := types.Hash{0xAB}
	var signing []byte
	switch kind {
	case "vote":
		signing = e.voteSigningMessage(view, h)
	case "commitvote":
		signing = e.commitSigningMessage(view, h)
	default:
		signing = e.timeoutSigningMessage(view)
	}
	sig := setup.keys[1].Sign(signing).Marshal()
	switch reason {
	case "bad-sig":
		sig = setup.keys[1].Sign([]byte("not the carrier")).Marshal()
	case "no-sig":
		sig = nil
	}
	switch kind {
	case "vote":
		return ConsensusMsg{Type: MsgVote, Payload: &Vote{View: view, BlockHash: h, Voter: sender, Signature: sig, HighTC: tc}}
	case "commitvote":
		return ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: view, BlockHash: h, Voter: sender, Signature: sig, HighTC: tc}}
	default:
		return ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: view, HighQC: GenesisQC(), Sender: sender, Signature: sig, HighTC: tc}}
	}
}

func TestRejectedCarrierRecordsNothing(t *testing.T) {
	const advTCView = tcvAtView + 2 // viewAfterTC(12) = 13 > 10: advances
	for _, p1 := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		_, probe, _ := tcvNode(t, setup, p1)
		tcs := map[string]*TimeoutCertificate{
			"advancing":  tcvSign(t, setup, advTCView, probe.timeoutSigningMessage(advTCView), []int{0, 1, 2}, nil),
			"recordable": tcvSign(t, setup, tcvTCView, probe.timeoutSigningMessage(tcvTCView), []int{0, 1, 2}, nil),
		}
		for tcName, tc := range tcs {
			for _, kind := range []string{"vote", "commitvote", "timeout"} {
				for _, reason := range []string{"valid", "bad-sig", "non-member", "no-sig", "view-max", "view-zero"} {
					name := map[bool]string{true: "p1", false: "legacy"}[p1] + "/" + tcName + "/" + kind + "/" + reason
					t.Run(name, func(t *testing.T) {
						base, e, out := tcvNode(t, setup, p1)
						_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: rcCarrier(setup, e, kind, reason, tc)})
						e.mu.Lock()
						held, view := tcvView(e.roundState.HighestTC()), e.roundState.CurrentView()
						e.mu.Unlock()
						if reason == "valid" {
							// Liveness: a valid carrier still delivers the TC.
							if held != tc.View {
								t.Fatalf("valid carrier: held TC %d, want %d", held, tc.View)
							}
							if tcName == "advancing" && view != e.viewAfterTC(advTCView) {
								t.Fatalf("valid carrier: view %d, want %d", view, e.viewAfterTC(advTCView))
							}
							return
						}
						if held != 0 || view != tcvAtView {
							t.Fatalf("rejected carrier: held TC %d view %d, want none and %d", held, view, tcvAtView)
						}
						drainOutputs(out)
						tcvCheck(t, base, e, out, p1, 0) // not re-sent, not journalled
					})
				}
			}
		}
	}
}

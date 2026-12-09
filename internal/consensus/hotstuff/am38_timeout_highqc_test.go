// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// am38Engine returns the engine of view atView's leader, already at atView,
// and a sender index other than the leader.
func am38Engine(t *testing.T, setup *testSetup, atView ViewNumber) (*ConsensusEngine, chan EngineOutput, int) {
	t.Helper()
	leader := int(LeaderForView(atView, setup.vs))
	e, out := newTestEngine(t, setup, leader)
	if leader != int(e.LeaderForView(atView, setup.vs)) {
		t.Fatalf("engine leader rule differs from LeaderForView at view %d", atView)
	}
	e.mu.Lock()
	err := e.advanceToView(atView)
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("advanceToView(%d): %v", atView, err)
	}
	drainOutputs(out)
	return e, out, (leader + 1) % int(setup.vs.Len())
}

func am38Timeout(setup *testSetup, e *ConsensusEngine, view ViewNumber, sender int, highQC QuorumCertificate) *TimeoutMessage {
	return &TimeoutMessage{
		View:      view,
		HighQC:    highQC,
		Sender:    ValidatorIndex(sender),
		Signature: setup.keys[sender].Sign(e.timeoutSigningMessage(view)).Marshal(),
	}
}

func am38Deliver(t *testing.T, e *ConsensusEngine, tm *TimeoutMessage) error {
	t.Helper()
	return e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgTimeout, Payload: tm}})
}

// AM38 item 1 (a): a timeout for a view this node has left carries a high QC
// above its lock. The node adopts it, and its next proposal as leader
// justifies with that QC. Same for a current-view and a future-view timeout.
func TestAM38TimeoutHighQCAdopted(t *testing.T) {
	const atView = 3
	for _, tc := range []struct {
		name        string
		timeoutView ViewNumber
	}{
		{"late", atView - 1},
		{"current", atView},
		{"future", atView + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, out, sender := am38Engine(t, setup, atView)

			hidden := types.Hash{0x42}
			qc := buildPaperTestQC(t, setup, 2, hidden)
			if err := am38Deliver(t, e, am38Timeout(setup, e, tc.timeoutView, sender, qc.Clone())); err != nil {
				t.Fatalf("deliver timeout: %v", err)
			}
			if got := e.LockedQC(); got.View != 2 || got.BlockHash != hidden {
				t.Fatalf("lock = (view %d, %x), want the timeout's high QC (view 2, %x)", got.View, got.BlockHash[:2], hidden[:2])
			}
			if e.CurrentView() != atView {
				t.Fatalf("view moved to %d; one timeout must not advance it", e.CurrentView())
			}
			if tc.name != "late" {
				return
			}

			// The next proposal this leader makes justifies with the adopted QC.
			block := types.Hash{0xB1}
			e.rememberImported(block, hidden)
			drainOutputs(out)
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: block}); err != nil {
				t.Fatalf("onBlockReady: %v", err)
			}
			var proposal *Proposal
			for _, o := range drainOutputs(out) {
				if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgProposal {
					proposal = o.Message.Payload.(*Proposal)
				}
			}
			if proposal == nil {
				t.Fatal("leader did not propose")
			}
			if proposal.JustifyQC.View != 2 || proposal.JustifyQC.BlockHash != hidden {
				t.Fatalf("proposal justify = (view %d, %x), want the adopted QC", proposal.JustifyQC.View, proposal.JustifyQC.BlockHash[:2])
			}
		})
	}
}

// AM38 item 1 (b): a timeout whose high QC does not verify is never
// adopted. A valid high QC under a forged sender signature is not adopted
// either (P2P-OPEN row 1: nothing from a rejected carrier, superseding
// v1.3.1 G2); the timeout itself is not counted.
func TestAM38TimeoutUnverifiedHighQCNotAdopted(t *testing.T) {
	const atView = 3
	for _, timeoutView := range []ViewNumber{atView - 1, atView, atView + 1} {
		setup := newTestSetup(t, 4)
		e, _, sender := am38Engine(t, setup, atView)

		badQC := QuorumCertificate{
			View:               2,
			BlockHash:          types.Hash{0x99},
			AggregateSignature: []byte{0x01, 0x02, 0x03},
			Signers:            []bool{true, true, true, false},
		}
		_ = am38Deliver(t, e, am38Timeout(setup, e, timeoutView, sender, badQC))
		if got := e.LockedQC(); got.View != 0 {
			t.Fatalf("timeout view %d: bad high QC adopted (lock view %d)", timeoutView, got.View)
		}

		// A valid QC under a forged sender signature is not adopted; the
		// timeout is neither counted nor retained.
		forged := am38Timeout(setup, e, timeoutView, sender, buildPaperTestQC(t, setup, 2, types.Hash{0x77}).Clone())
		forged.Signature = setup.keys[(sender+1)%4].Sign(e.timeoutSigningMessage(timeoutView)).Marshal()
		_ = am38Deliver(t, e, forged)
		if got := e.LockedQC(); got.View != 0 {
			t.Fatalf("timeout view %d: valid high QC under a forged signature adopted (lock view %d)", timeoutView, got.View)
		}
		e.mu.Lock()
		counted := e.timeoutCollector != nil && e.timeoutCollector.TimeoutCount() > 0
		retained := e.futureTimeouts[ValidatorIndex(sender)] != nil
		e.mu.Unlock()
		if counted || retained {
			t.Fatalf("timeout view %d: forged timeout counted=%v retained=%v", timeoutView, counted, retained)
		}
	}
}

// AM38 item 1 (c): a timeout carrying a QC below the lock leaves the lock as
// it is.
func TestAM38TimeoutLowerHighQCKeepsLock(t *testing.T) {
	const atView = 5
	for _, timeoutView := range []ViewNumber{atView - 1, atView, atView + 1} {
		setup := newTestSetup(t, 4)
		e, _, sender := am38Engine(t, setup, atView)

		high := buildPaperTestQC(t, setup, 4, types.Hash{0x44})
		e.mu.Lock()
		e.roundState.UpdateLockedQC(high)
		e.mu.Unlock()

		low := buildPaperTestQC(t, setup, 2, types.Hash{0x22})
		if err := am38Deliver(t, e, am38Timeout(setup, e, timeoutView, sender, low.Clone())); err != nil {
			t.Fatalf("timeout view %d: deliver: %v", timeoutView, err)
		}
		if got := e.LockedQC(); got.View != 4 || got.BlockHash != high.BlockHash {
			t.Fatalf("timeout view %d: lock = view %d, want 4", timeoutView, got.View)
		}
	}
}

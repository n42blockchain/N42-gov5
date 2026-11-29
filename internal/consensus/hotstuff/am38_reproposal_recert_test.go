// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// am38RecertProposal returns the proposal broadcast in outs, or nil.
func am38RecertProposal(outs []EngineOutput) *Proposal {
	for _, o := range outs {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgProposal {
			return o.Message.Payload.(*Proposal)
		}
	}
	return nil
}

// AM38 item 6, re-proposal edge: block B (header view h) was sealed on
// parent P while the lock was a QC for P below h. The leader of a later view
// v decides to re-propose B (the miner's gate passes: lock view < h), and
// before the proposal goes out a late Timeout HighQC re-certifies P at a
// view q >= h (AM38 item 1 adopts it without rotating the view). The
// proposal justifies with the lock read at proposal time, QC(P, q), so
// justify.view < header.view fails at every honest voter.
//
// This test documents the current behaviour: the leader proposes B anyway
// and the voter refuses it under reason="header_view"; the view can only
// time out.
func TestAM38ReproposalAfterParentRecertified(t *testing.T) {
	const (
		view       ViewNumber = 6 // the re-proposing leader's view
		headerView ViewNumber = 3 // B was sealed in view 3
		oldLock    ViewNumber = 2 // QC(P) when B was sealed
	)
	for _, recert := range []ViewNumber{headerView, headerView + 1} {
		t.Run("", func(t *testing.T) {
			// B is a real profile-1 header so the miner's gate decodes it.
			f := newP1Fixture(t)
			parentHdr := f.chainOf(1)[1]
			bHdr := f.seal(f.child(parentHdr, headerView, nil))
			parent, b := parentHdr.Hash(), bHdr.Hash()

			setup := newTestSetup(t, 4)
			leader := int(LeaderForView(view, setup.vs))
			e, out := newP1Engine(t, setup, leader)
			if leader != int(e.LeaderForView(view, setup.vs)) {
				t.Fatal("engine leader rule differs from LeaderForView")
			}
			f.hs.lock.Lock()
			f.hs.engine = e
			f.hs.lock.Unlock()
			e.mu.Lock()
			if err := e.advanceToView(view); err != nil {
				t.Fatal(err)
			}
			e.roundState.lockedQC = p1VoteQC(t, setup, p1TestIdentity, oldLock, parent)
			e.mu.Unlock()
			drainOutputs(out)
			e.noteProfile1HeaderView(b, headerView) // recorded when B was sealed
			e.rememberImported(b, parent)

			// The miner's gate at decision time: B is still proposable.
			if f.hs.ReproposalSuperseded(bHdr) {
				t.Fatal("B superseded under lock view 2; the gate should let the re-proposal through")
			}

			// A late timeout re-certifies P at view recert >= h.
			sender := (leader + 1) % int(setup.vs.Len())
			if err := am38Deliver(t, e, am38Timeout(setup, e, view-1, sender, p1VoteQC(t, setup, p1TestIdentity, recert, parent))); err != nil {
				t.Fatalf("deliver timeout: %v", err)
			}
			if got := e.LockedQC(); got.View != recert || got.BlockHash != parent || e.CurrentView() != view {
				t.Fatalf("lock = (view %d, %x) at view %d, want QC(P, %d) at view %d", got.View, got.BlockHash[:2], e.CurrentView(), recert, view)
			}
			if !f.hs.ReproposalSuperseded(bHdr) {
				t.Fatal("B not superseded after the re-certification")
			}
			drainOutputs(out)

			// The re-proposal reaches the engine after the lock moved.
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: b}); err != nil {
				t.Fatalf("onBlockReady: %v", err)
			}
			proposal := am38RecertProposal(drainOutputs(out))
			if proposal == nil {
				t.Fatal("leader did not propose B")
			}
			if proposal.JustifyQC.View != recert || proposal.JustifyQC.BlockHash != parent {
				t.Fatalf("proposal justify = (view %d, %x), want QC(P, %d)", proposal.JustifyQC.View, proposal.JustifyQC.BlockHash[:2], recert)
			}

			// An honest voter refuses it: justify view >= header view.
			voter, vout := newP1Engine(t, setup, sender)
			voter.mu.Lock()
			if err := voter.advanceToView(view); err != nil {
				t.Fatal(err)
			}
			voter.mu.Unlock()
			drainOutputs(vout)
			if err := p1Deliver(voter, MsgProposal, proposal); err != nil {
				t.Fatalf("voter: %v", err)
			}
			before := refusedCount("header_view")
			voter.noteProfile1HeaderView(b, headerView) // the vote-time header check
			p1Event(t, voter, EventBlockImported, parent, types.Hash{})
			p1Event(t, voter, EventBlockChecked, b, parent)
			if n := p1Votes(vout, MsgVote); n != 0 {
				t.Fatalf("voter cast %d votes for an out-of-range re-proposal", n)
			}
			if refusedCount("header_view")-before != 1 {
				t.Fatal("header_view refusal not counted")
			}
		})
	}
}

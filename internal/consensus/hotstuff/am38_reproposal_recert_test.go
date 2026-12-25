// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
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
// parent P while the lock was a QC for P below h. The same leader, in a later
// view v of its tenure (leader(h) == leader(v)), decides to re-propose B (the miner's gate passes: lock view < h), and
// before the proposal goes out a late Timeout HighQC re-certifies P at a
// view q >= h (AM38 item 1 adopts it without rotating the view). The
// proposal justifies with the lock read at proposal time, QC(P, q), so
// justify.view < header.view fails at every honest voter.
//
// The voters' refusal is the rule; the leader must not spend its view on
// it. onBlockReady drops B (the lock is read there, after the adoption),
// the phase stays WaitingForProposal, and the fresh block the leader seals
// for this view (header view v) is proposed with justify QC(P, q) and voted.
func TestAM38ReproposalAfterParentRecertified(t *testing.T) {
	const (
		tenure     uint64     = 4 // views 4-7 have one leader
		view       ViewNumber = 7 // the re-proposing leader's view
		headerView ViewNumber = 5 // B was sealed in view 5, same tenure
		oldLock    ViewNumber = 3 // QC(P) when B was sealed
	)
	for _, recert := range []ViewNumber{headerView, headerView + 1} {
		t.Run("", func(t *testing.T) {
			// B is a real profile-1 header so the miner's gate decodes it.
			f := newP1Fixture(t)
			parentHdr := f.chainOf(1)[1]
			bHdr := f.seal(f.child(parentHdr, headerView, nil))
			parent, b := parentHdr.Hash(), bHdr.Hash()

			setup := newTestSetup(t, 4)
			leader := int(LeaderForViewWithTenure(view, setup.vs, tenure))
			e, out := newP1Engine(t, setup, leader)
			e.leaderTenure = tenure
			if leader != int(e.LeaderForView(headerView, setup.vs)) {
				t.Fatal("test setup: B's header view is not in the leader's tenure")
			}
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

			// The re-proposal reaches the engine after the lock moved: dropped.
			before := metricProposalHeaderView.Get()
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: b}); err != nil {
				t.Fatalf("onBlockReady: %v", err)
			}
			dropOuts := drainOutputs(out)
			if p := am38RecertProposal(dropOuts); p != nil {
				t.Fatalf("leader proposed B (justify view %d, header view %d): no honest voter can vote it", p.JustifyQC.View, headerView)
			}
			// The producer is asked once for a fresh block on the lock's block.
			if r := am38Rebuilds(dropOuts); len(r) != 1 || r[0].View != view || r[0].Hash != parent {
				t.Fatalf("rebuild requests %+v, want one for view %d on P", r, view)
			}
			// (a) no loop: a second drop in the same view asks again never.
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: b}); err != nil {
				t.Fatalf("onBlockReady again: %v", err)
			}
			if again := drainOutputs(out); am38RecertProposal(again) != nil || len(am38Rebuilds(again)) != 0 {
				t.Fatal("second drop in the view proposed or asked for another rebuild")
			}
			if metricProposalHeaderView.Get()-before != 2 { // both drops
				t.Fatal("hotstuff_proposal_header_view_total not counted")
			}
			if ph := e.roundState.Phase(); ph != PhaseWaitingForProposal {
				t.Fatalf("phase %v after the drop, want WaitingForProposal", ph)
			}

			// Had it gone out, an honest voter would refuse it.
			voter, vout := am38RecertVoter(t, setup, sender, view, tenure)
			if err := p1Deliver(voter, MsgProposal, p1Proposal(setup, p1TestIdentity, view, b, p1VoteQC(t, setup, p1TestIdentity, recert, parent), leader)); err != nil {
				t.Fatalf("voter: %v", err)
			}
			refusedBefore := refusedCount("header_view")
			voter.noteProfile1HeaderView(b, headerView) // the vote-time header check
			p1Event(t, voter, EventBlockImported, parent, types.Hash{})
			p1Executed(t, voter, b, parent) // executed locally
			p1Event(t, voter, EventBlockChecked, b, parent)
			if n := p1Votes(vout, MsgVote); n != 0 {
				t.Fatalf("voter cast %d votes for an out-of-range re-proposal", n)
			}
			if refusedCount("header_view")-refusedBefore != 1 {
				t.Fatal("header_view refusal not counted")
			}

			// The fresh block for this view, sealed by the rebuild, goes out
			// in the same view (no timeout) and is voted.
			fresh := types.Hash{0xF1, byte(recert)}
			e.noteProfile1HeaderView(fresh, view)
			e.rememberImported(fresh, parent)
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: fresh}); err != nil {
				t.Fatalf("onBlockReady(fresh): %v", err)
			}
			proposal := am38RecertProposal(drainOutputs(out))
			if proposal == nil || proposal.BlockHash != fresh {
				t.Fatal("leader did not propose the fresh block")
			}
			if e.CurrentView() != view {
				t.Fatalf("view moved to %d before the fresh proposal", e.CurrentView())
			}
			// (b) no double proposal: a further seal in this view is dropped.
			late := types.Hash{0xF2, byte(recert)}
			e.noteProfile1HeaderView(late, view)
			e.rememberImported(late, parent)
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: late}); err != nil {
				t.Fatalf("onBlockReady(late): %v", err)
			}
			if again := drainOutputs(out); am38RecertProposal(again) != nil || len(am38Rebuilds(again)) != 0 {
				t.Fatal("a second block was proposed, or a rebuild requested, after the fresh proposal")
			}
			if proposal.JustifyQC.View != recert || proposal.JustifyQC.BlockHash != parent {
				t.Fatalf("fresh justify = (view %d, %x), want QC(P, %d)", proposal.JustifyQC.View, proposal.JustifyQC.BlockHash[:2], recert)
			}
			voter2, vout2 := am38RecertVoter(t, setup, sender, view, tenure)
			if err := p1Deliver(voter2, MsgProposal, proposal); err != nil {
				t.Fatalf("voter: %v", err)
			}
			p1Event(t, voter2, EventBlockImported, parent, types.Hash{})
			p1Executed(t, voter2, fresh, parent) // executed locally
			p1Event(t, voter2, EventBlockChecked, fresh, parent)
			if n := p1Votes(vout2, MsgVote); n != 1 {
				t.Fatalf("voter cast %d votes for the fresh block, want 1", n)
			}
		})
	}
}

// am38Rebuilds returns the OutputRebuild requests in outs.
func am38Rebuilds(outs []EngineOutput) []EngineOutput {
	var r []EngineOutput
	for _, o := range outs {
		if o.Type == OutputRebuild {
			r = append(r, o)
		}
	}
	return r
}

// The service turns OutputRebuild into a block production on the lock's
// block, only while its view is current and led by this node.
func TestAM38ServiceRebuildTriggersProduction(t *testing.T) {
	s, _, producer := hsTNewOutputService(t)
	ce := s.engine.Engine()
	view := ce.CurrentView()
	if !ce.IsCurrentLeader() {
		for v := view + 1; ; v++ {
			ce.mu.Lock()
			err := ce.advanceToView(v)
			ce.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if ce.IsCurrentLeader() {
				view = v
				break
			}
		}
	}
	lock := ce.LockedQC().BlockHash
	s.handleOutput(EngineOutput{Type: OutputRebuild, View: view - 1, Hash: lock}, time.Time{})
	if len(producer.triggered) != 0 {
		t.Fatal("rebuild for a past view triggered production")
	}
	s.handleOutput(EngineOutput{Type: OutputRebuild, View: view, Hash: lock}, time.Time{})
	if len(producer.triggered) != 1 || producer.triggered[0] != lock {
		t.Fatalf("triggered %v, want one build on the lock's block", producer.triggered)
	}
}

// am38RecertVoter is a profile-1 validator at view under tenure.
func am38RecertVoter(t *testing.T, setup *testSetup, idx int, view ViewNumber, tenure uint64) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	v, out := newP1Engine(t, setup, idx)
	v.leaderTenure = tenure
	v.mu.Lock()
	v.roundState.RecordTimeoutView(view - 1) // it is among the signers of the QC
	err := v.advanceToView(view)
	v.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	return v, out
}

// Seal records the header view of this node's own profile-1 block, which
// onBlockReady reads back.
func TestAM38SealRecordsHeaderView(t *testing.T) {
	f := newP1Fixture(t)
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	const view = 3
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])

	parent := f.chainOf(1)[1]
	results := make(chan block.IBlock, 1)
	if err := f.hs.Seal(f.chain, block.NewBlock(f.child(parent, view, nil), nil), results, make(chan struct{})); err != nil {
		t.Fatalf("seal: %v", err)
	}
	sealed := <-results
	if v, ok := e.profile1HeaderView(sealed.Hash()); !ok || v != view {
		t.Fatalf("recorded header view = (%d, %v), want (%d, true)", v, ok, view)
	}
}

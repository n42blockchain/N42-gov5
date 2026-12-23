// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// v1.3.1 G2 (AM38 item 1): every VERIFIED QC above the lock raises it,
// whatever carried it, without a vote.

package hotstuff

import (
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// v131FollowerAt is profile-1 validator 0 at a view it does not lead.
func v131FollowerAt(t *testing.T, setup *testSetup, atLeast ViewNumber) (*ConsensusEngine, chan EngineOutput, ViewNumber) {
	t.Helper()
	view := atLeast
	for LeaderForView(view, setup.vs) == 0 {
		view++
	}
	e, out := newP1Engine(t, setup, 0)
	e.mu.Lock()
	err := e.advanceToView(view)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	return e, out, view
}

func v131Lock(e *ConsensusEngine) QuorumCertificate { return e.LockedQC() }

func v131WantLock(t *testing.T, e *ConsensusEngine, view ViewNumber, block types.Hash) {
	t.Helper()
	if l := v131Lock(e); l.View != view || l.BlockHash != block {
		t.Fatalf("lock view %d block %x, want view %d block %x", l.View, l.BlockHash[:2], view, block[:2])
	}
}

func v131NoVotes(t *testing.T, out chan EngineOutput) {
	t.Helper()
	outs := drainOutputs(out)
	if n := countOutputs(outs, OutputSendToValidator, MsgVote) + countOutputs(outs, OutputSendToValidator, MsgCommitVote); n != 0 {
		t.Fatalf("adoption cast %d votes", n)
	}
}

// (a) A PrepareQC refused by E7a still raises the lock.
func TestV131G2PrepareQCRefusedByE7aRaisesLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := v131FollowerAt(t, setup, 3)
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	blk := types.Hash{0x71}
	pqc := &PrepareQCMsg{View: v, BlockHash: blk, QC: p1VoteQC(t, setup, p1TestIdentity, v, blk)}
	if err := p1Deliver(e, MsgPrepareQC, pqc); err != nil {
		t.Fatal(err)
	}
	v131WantLock(t, e, v, blk)
	v131NoVotes(t, out)
}

// (b) A held PrepareQC dropped at the timeout raises the lock first, so the
// Timeout carries it as its high QC.
func TestV131G2HeldPrepareQCDroppedAtTimeoutRaisesLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := v131FollowerAt(t, setup, 3)
	blk := types.Hash{0x72}
	pqc := &PrepareQCMsg{View: v, BlockHash: blk, QC: p1VoteQC(t, setup, p1TestIdentity, v, blk)}
	if err := p1Deliver(e, MsgPrepareQC, pqc); err != nil {
		t.Fatal(err)
	}
	if e.pendingCommitQC == nil {
		t.Fatal("PrepareQC for an unimported block was not held")
	}
	if l := v131Lock(e); l.View == v {
		t.Fatal("held PrepareQC moved the lock before the vote")
	}
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	v131WantLock(t, e, v, blk)
	var tm *TimeoutMessage
	for _, o := range drainOutputs(out) {
		if o.Message != nil && o.Message.Type == MsgTimeout {
			tm = o.Message.Payload.(*TimeoutMessage)
		}
		if o.Message != nil && o.Message.Type == MsgCommitVote {
			t.Fatal("commit vote cast at the timeout")
		}
	}
	if tm == nil || tm.HighQC.View != v || tm.HighQC.BlockHash != blk {
		t.Fatalf("Timeout high QC %+v, want the dropped PrepareQC", tm)
	}
}

// (c) A late Decide whose CommitQC is above the lock raises it; a forged
// one does not.
func TestV131G2LateDecideRaisesLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, _ := v131FollowerAt(t, setup, 6)
	blk := types.Hash{0x73}
	forged := p1VoteQC(t, setup, p1TestIdentity, 4, blk) // prepare domain: not a CommitQC
	if err := p1Deliver(e, MsgDecide, &Decide{View: 4, BlockHash: blk, CommitQC: forged}); err != nil {
		t.Fatal(err)
	}
	if v131Lock(e).View != 0 {
		t.Fatal("a prepare-domain Decide certificate raised the lock")
	}
	d := &Decide{View: 4, BlockHash: blk, CommitQC: p1CommitQC(t, setup, p1TestIdentity, 4, blk)}
	if err := p1Deliver(e, MsgDecide, d); err != nil {
		t.Fatal(err)
	}
	v131WantLock(t, e, 4, blk)
	v131NoVotes(t, out)
}

// (d) A late NewView whose TC high QC is above the lock raises it.
func TestV131G2LateNewViewRaisesLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := v131FollowerAt(t, setup, 6)
	blk := types.Hash{0x74}
	tc := p1TestTC(t, setup, 3)
	tc.HighQC = p1VoteQC(t, setup, p1TestIdentity, 3, blk)
	nv := &NewViewMsg{View: 4, TimeoutCert: *tc, Leader: LeaderForView(4, setup.vs)}
	nv.Signature = setup.keys[nv.Leader].Sign(e.newViewSigningMessage(nv.View)).Marshal()
	if nv.View >= v {
		t.Fatalf("test setup: NewView view %d not late at %d", nv.View, v)
	}
	if err := p1Deliver(e, MsgNewView, nv); err != nil {
		t.Fatal(err)
	}
	v131WantLock(t, e, 3, blk)
	v131NoVotes(t, out)
}

// (e) tryQCViewJump verifies a carried CommitQC in the commit domain: a
// far-future proposal justified by a CommitQC jumps the view and raises the
// lock.
func TestV131G2QCViewJumpAcceptsCommitDomainJustify(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	qcView := ViewNumber(FutureViewWindow + 20)
	blk := types.Hash{0x75}
	p := p1Proposal(setup, p1TestIdentity, qcView+5, types.Hash{0x76},
		p1CommitQC(t, setup, p1TestIdentity, qcView, blk), int(LeaderForView(qcView+5, setup.vs)))
	_ = p1Deliver(e, MsgProposal, p)
	if got := e.CurrentView(); got != qcView+1 {
		t.Fatalf("view %d after a commit-domain justify, want %d", got, qcView+1)
	}
	v131WantLock(t, e, qcView, blk)
}

// (f) A late PrepareQC raises the lock, without a vote.
func TestV131G2LatePrepareQCRaisesLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, _ := v131FollowerAt(t, setup, 6)
	blk := types.Hash{0x77}
	pqc := &PrepareQCMsg{View: 4, BlockHash: blk, QC: p1VoteQC(t, setup, p1TestIdentity, 4, blk)}
	_ = p1Deliver(e, MsgPrepareQC, pqc)
	v131WantLock(t, e, 4, blk)
	v131NoVotes(t, out)
	// A mis-bound envelope is ignored.
	bad := &PrepareQCMsg{View: 5, BlockHash: blk, QC: p1VoteQC(t, setup, p1TestIdentity, 4, blk)}
	_ = p1Deliver(e, MsgPrepareQC, bad)
	v131WantLock(t, e, 4, blk)
}

// (g) A late proposal's justify and piggybacked PrepareQC raise the lock.
func TestV131G2LateProposalRaisesLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, _ := v131FollowerAt(t, setup, 8)
	j, b := types.Hash{0x78}, types.Hash{0x79}
	p := p1Proposal(setup, p1TestIdentity, 5, types.Hash{0x7A}, p1VoteQC(t, setup, p1TestIdentity, 3, j),
		int(LeaderForView(5, setup.vs)))
	_ = p1Deliver(e, MsgProposal, p)
	v131WantLock(t, e, 3, j)

	piggy := p1VoteQC(t, setup, p1TestIdentity, 4, b)
	p2 := p1Proposal(setup, p1TestIdentity, 6, types.Hash{0x7B}, p1VoteQC(t, setup, p1TestIdentity, 3, j),
		int(LeaderForView(6, setup.vs)))
	p2.PrepareQC = &piggy
	_ = p1Deliver(e, MsgProposal, p2)
	v131WantLock(t, e, 4, b)
	v131NoVotes(t, out)
}

// (h) The verified justify of a proposal whose block is refused under AM38
// item 6 (not_proposer_block) raises the lock: processProposal adopts the
// justify before any vote gate runs.
func TestV131G2NotProposerBlockJustifyRaisesLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := v131FollowerAt(t, setup, 3)
	parent, blk := types.Hash{0x7C}, types.Hash{0x7D}
	// Header sealed in view v-1 by its (different) leader.
	if LeaderForView(v-1, setup.vs) == LeaderForView(v, setup.vs) {
		t.Fatal("test setup: views share a leader")
	}
	e.noteProfile1HeaderView(blk, v-1)
	p := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-2, parent),
		int(LeaderForView(v, setup.vs)))
	if err := p1Deliver(e, MsgProposal, p); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Event(t, e, EventBlockChecked, blk, parent)
	v131NoVotes(t, out)
	v131WantLock(t, e, v-2, parent)
}

// (i) Nothing of a Timeout whose sender signature fails is used, its verified
// high QC neither: current, late and future views. The same Timeout, signed,
// raises the lock.
func TestTimeoutBadSenderHighQCNotUsed(t *testing.T) {
	for _, tc := range []struct {
		name string
		rel  int
	}{{"late", -1}, {"current", 0}, {"future", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, _, v := v131FollowerAt(t, setup, 5)
			tv := ViewNumber(int(v) + tc.rel)
			blk := types.Hash{0x7E, byte(tc.rel + 1)}
			before := v131Lock(e)
			tm := am38Timeout(setup, e, tv, 2, p1VoteQC(t, setup, p1TestIdentity, v-2, blk))
			good := tm.Signature
			tm.Signature = setup.keys[3].Sign(e.timeoutSigningMessage(tv)).Marshal() // not sender 2's
			var bad *InvalidSignatureError
			if err := am38Deliver(t, e, tm); !errors.As(err, &bad) {
				t.Fatalf("forged timeout: %v, want a signature error", err)
			}
			v131WantLock(t, e, before.View, before.BlockHash)
			e.mu.Lock()
			counted := e.timeoutCollector != nil && e.timeoutCollector.TimeoutCount() > 0
			retained := e.futureTimeouts[2] != nil
			e.mu.Unlock()
			if counted || retained {
				t.Fatalf("timeout with a bad sender signature counted=%v retained=%v", counted, retained)
			}
			tm.Signature = good
			if err := am38Deliver(t, e, tm); err != nil {
				t.Fatal(err)
			}
			v131WantLock(t, e, v-2, blk)
		})
	}
}

// A certificate is looked at only when its bringer signed: late Proposal, late
// NewView, and a Proposal beyond the window.
func TestCarriedQCNeedsTheSendersSignature(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, road := range []string{"late proposal", "late newview", "far proposal"} {
		for _, signed := range []bool{false, true} {
			e, _, v := v131FollowerAt(t, setup, 8)
			blk := types.Hash{0x91}
			qc := p1VoteQC(t, setup, p1TestIdentity, v-3, blk)
			before := v131Lock(e)
			view, typ := v-2, MsgProposal
			var payload interface{}
			var sig *[]byte
			switch road {
			case "late newview":
				tc := p1TestTC(t, setup, view-1)
				tc.HighQC = qc
				leader := LeaderForView(view, setup.vs)
				nv := &NewViewMsg{View: view, TimeoutCert: *tc, Leader: leader,
					Signature: setup.keys[leader].Sign(e.newViewSigningMessage(view)).Marshal()}
				typ, payload, sig = MsgNewView, nv, &nv.Signature
			default:
				if road == "far proposal" {
					view = v + FutureViewWindow + 10
				}
				p := p1Proposal(setup, p1TestIdentity, view, types.Hash{0x92}, qc, int(LeaderForView(view, setup.vs)))
				payload, sig = p, &p.Signature
			}
			if !signed {
				*sig = setup.keys[0].Sign([]byte("another message")).Marshal()
			}
			hits := pairingChecks.Load()
			err := p1Deliver(e, typ, payload)
			if signed {
				if err != nil {
					t.Fatalf("%s: %v", road, err)
				}
				v131WantLock(t, e, v-3, blk)
				continue
			}
			if err == nil {
				t.Fatalf("%s: a forged message was taken", road)
			}
			v131WantLock(t, e, before.View, before.BlockHash)
			if n := pairingChecks.Load() - hits; n > 1 {
				t.Fatalf("%s: %d checks for a forged message, want the signature's only", road, n)
			}
		}
	}
}

// The evidence pair of a late proposal is complete, also beside a proposal with
// a false signature.
func TestLateProposalPairInAnyOrder(t *testing.T) {
	a, b := types.Hash{0xAA}, types.Hash{0xBB}
	setup, e, ch := lateProposalEngine(t)
	forged := eqProposal(e, setup, 1, a)
	forged.Signature = setup.keys[(forged.Proposer+1)%4].Sign(e.proposalSigningMessage(1, a)).Marshal()
	deliverProposal(t, e, forged)
	if len(e.lateProposals) != 0 {
		t.Fatal("a proposal with a false signature was kept")
	}
	deliverProposal(t, e, eqProposal(e, setup, 1, a))
	deliverProposal(t, e, eqProposal(e, setup, 1, b))
	checkProposalEvidence(t, setup, drainOutputs(ch), 1, a, b)
}

// v1.3.1b (2a): a far-future message whose verified QC does not move the
// view (qc.view+1 <= current view) still raises the lock.
func TestV131G2QCViewJumpNoAdvanceRaisesLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := v131FollowerAt(t, setup, 6)
	blk := types.Hash{0xA1}
	msgView := v + FutureViewWindow + 10
	p := p1Proposal(setup, p1TestIdentity, msgView, types.Hash{0xA2},
		p1VoteQC(t, setup, p1TestIdentity, v-2, blk), int(LeaderForView(msgView, setup.vs)))
	_ = p1Deliver(e, MsgProposal, p)
	if e.CurrentView() != v {
		t.Fatalf("view moved to %d", e.CurrentView())
	}
	v131WantLock(t, e, v-2, blk)
	v131NoVotes(t, out)
}

// v1.3.1b (2b): a PrepareQC refused by the extends rule (verified, block
// durable, but not on the justify's branch) still raises the lock.
func TestV131G2PrepareQCRefusedByExtendsRaisesLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := v131FollowerAt(t, setup, 4)
	blk, parent, other := types.Hash{0xA3}, types.Hash{0xA4}, types.Hash{0xA5}
	leader := int(LeaderForView(v, setup.vs))
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-2, parent), leader)); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, other, types.Hash{})
	p1Event(t, e, EventBlockImported, blk, other) // durable, parent != justify block
	drainOutputs(out)
	pqc := &PrepareQCMsg{View: v, BlockHash: blk, QC: p1VoteQC(t, setup, p1TestIdentity, v, blk)}
	if err := p1Deliver(e, MsgPrepareQC, pqc); err != nil {
		t.Fatal(err)
	}
	v131WantLock(t, e, v, blk)
	v131NoVotes(t, out)
}

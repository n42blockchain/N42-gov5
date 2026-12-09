// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM36 item 5 (a proposal's justify QC view is below the proposal's view):
// the shared vector rows in every mode, the stateless verdict on each
// ingress, and the header rules the proposal rule leaves alone.

package hotstuff

import (
	"context"
	"testing"
	"time"

	"github.com/holiman/uint256"
	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/params"
)

// justifyViewRow is one row of the cross-client vector: a proposal for
// ProposalView justified by a valid QC for JustifyView, delivered to a
// receiver in ProposalView that has not seen the QC. LockUnchanged is
// judged only by TestProposalJustifyViewRejectedQCPolicy (held policy).
type justifyViewRow struct {
	Name          string
	ProposalView  ViewNumber
	JustifyView   ViewNumber
	WantRejected  bool
	LockUnchanged bool
	ViewUnchanged bool
}

// justifyViewRows: the two malformed rows the shared vector names, plus a
// well-formed control (its QC is adopted into the lock).
var justifyViewRows = []justifyViewRow{
	{Name: "justify == view", ProposalView: 5, JustifyView: 5, WantRejected: true, LockUnchanged: true, ViewUnchanged: true},
	{Name: "justify > view", ProposalView: 5, JustifyView: 7, WantRejected: true, LockUnchanged: true, ViewUnchanged: true},
	{Name: "justify < view (control)", ProposalView: 5, JustifyView: 4, WantRejected: false, LockUnchanged: false, ViewUnchanged: true},
}

// runJustifyViewRow delivers row's proposal in mode (p1, legacy, legacy2p)
// to a receiver in startView (the row's proposal view when 0) and checks
// rejected, view unchanged and proposal recorded; it returns the lock
// before and after, which only the held-policy test judges.
func runJustifyViewRow(t *testing.T, mode string, row justifyViewRow, startView ViewNumber) (lockBefore, lockAfter QuorumCertificate) {
	t.Helper()
	if startView == 0 {
		startView = row.ProposalView
	}
	setup := newTestSetup(t, 4)
	var (
		e        *ConsensusEngine
		voteMsg  func(ViewNumber, types.Hash) []byte
		propMsg  func(ViewNumber, types.Hash) []byte
		qcBlock  = types.Hash{0x5A, 0x01}
		propHash = types.Hash{0x5A, 0x02}
	)
	switch mode {
	case "p1":
		e, _ = newP1Engine(t, setup, 0)
		voteMsg = func(v ViewNumber, h types.Hash) []byte { return H2V4VoteSigningMessage(p1TestIdentity, v, h) }
		propMsg = func(v ViewNumber, h types.Hash) []byte {
			return H2V4ProposalSigningMessage(p1TestIdentity, v, h, types.Hash{})
		}
	case "legacy", "legacy2p":
		e, _ = newTestEngine(t, setup, 0)
		e.SetTwoPhaseVote(mode == "legacy2p")
		voteMsg, propMsg = SigningMessage, SigningMessage
	default:
		t.Fatalf("mode %q", mode)
	}
	e.SetVoteJournal(&pjRecorder{})
	e.mu.Lock()
	if err := e.advanceToView(startView); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()
	leader := int(e.LeaderForView(row.ProposalView, setup.vs))
	if leader == 0 {
		t.Fatal("receiver leads the view")
	}
	qc := p1QC(t, setup.keys, setup.vs, row.JustifyView, qcBlock, voteMsg(row.JustifyView, qcBlock), 1, 2, 3)
	prop := &Proposal{View: row.ProposalView, BlockHash: propHash, JustifyQC: qc, Proposer: ValidatorIndex(leader),
		Signature: setup.keys[leader].Sign(propMsg(row.ProposalView, propHash)).Marshal()}

	lockBefore, viewBefore := e.LockedQC(), e.CurrentView()
	journalled := e.voteJournal.(*pjRecorder)
	err := p1Deliver(e, MsgProposal, prop)
	_, rejected := err.(*InvalidQCError)
	if rejected != row.WantRejected {
		t.Fatalf("rejected %v (err %v), want %v", rejected, err, row.WantRejected)
	}
	if row.WantRejected {
		for _, st := range journalled.states {
			if st.LastVotedView == row.ProposalView {
				t.Fatalf("vote journalled for view %d", row.ProposalView)
			}
		}
	}
	if same := e.CurrentView() == viewBefore; same != row.ViewUnchanged {
		t.Fatalf("view %d -> %d, want unchanged=%v", viewBefore, e.CurrentView(), row.ViewUnchanged)
	}
	e.mu.Lock()
	_, recorded := e.pendingProposals[row.ProposalView]
	e.mu.Unlock()
	if startView == row.ProposalView && recorded == row.WantRejected {
		t.Fatalf("proposal recorded %v, want %v", recorded, !row.WantRejected)
	}
	return lockBefore, e.LockedQC()
}

// The shared vector rows, one table per mode.
func TestProfile1ProposalJustifyBelowViewVectorRows(t *testing.T) {
	for _, row := range justifyViewRows {
		t.Run(row.Name, func(t *testing.T) { runJustifyViewRow(t, "p1", row, 0) })
	}
}

func TestLegacyProposalJustifyBelowViewVectorRows(t *testing.T) {
	for _, row := range justifyViewRows {
		t.Run(row.Name, func(t *testing.T) { runJustifyViewRow(t, "legacy", row, 0) })
	}
}

func TestLegacy2PProposalJustifyBelowViewVectorRows(t *testing.T) {
	for _, row := range justifyViewRows {
		t.Run(row.Name, func(t *testing.T) { runJustifyViewRow(t, "legacy2p", row, 0) })
	}
}

// The HELD policy (adoptRejectedProposalQC, proposal.go): the justify QC of
// a refused proposal is not adopted, so the lock is unchanged, for a
// receiver in the proposal's view, beyond its future window (no QC view
// jump either) and past it (no late-message adoption). This is the only
// test that asserts the lock for a refused proposal: flipping the policy
// flips exactly this test.
func TestProposalJustifyViewRejectedQCPolicy(t *testing.T) {
	for _, mode := range []string{"p1", "legacy", "legacy2p"} {
		for _, row := range justifyViewRows {
			for _, start := range []struct {
				name string
				view func(row justifyViewRow) ViewNumber
			}{
				{"in view", func(r justifyViewRow) ViewNumber { return r.ProposalView }},
				{"after view", func(r justifyViewRow) ViewNumber { return r.JustifyView + 1 }},
			} {
				name := mode + "/" + row.Name + "/" + start.name
				t.Run(name, func(t *testing.T) {
					sv := start.view(row)
					r := row
					if sv != row.ProposalView {
						if !row.WantRejected {
							t.Skip("control row: a late well-formed proposal is not this policy")
						}
						r.ViewUnchanged = true
					}
					before, after := runJustifyViewRow(t, mode, r, sv)
					same := before.View == after.View && before.BlockHash == after.BlockHash
					if same != row.LockUnchanged {
						t.Fatalf("lock %d -> %d, want unchanged=%v", before.View, after.View, row.LockUnchanged)
					}
				})
			}
		}
	}
	// Beyond the future window the refused proposal's QC must not jump the
	// view or raise the lock (on main it did both, tryQCViewJump).
	for _, mode := range []string{"p1", "legacy", "legacy2p"} {
		t.Run(mode+"/beyond window", func(t *testing.T) {
			v := ViewNumber(1 + FutureViewWindow + 10)
			r := justifyViewRow{Name: "beyond", ProposalView: v, JustifyView: v + 2, WantRejected: true, LockUnchanged: true, ViewUnchanged: true}
			before, after := runJustifyViewRow(t, mode, r, 1)
			if before.View != after.View || before.BlockHash != after.BlockHash {
				t.Fatalf("lock %d -> %d", before.View, after.View)
			}
		})
	}
}

// The stateless check: the same on every chain, Proposals only.
func TestCheckConsensusMsgJustify(t *testing.T) {
	qc := func(v ViewNumber) QuorumCertificate { return QuorumCertificate{View: v} }
	for _, c := range []struct {
		name string
		msg  *ConsensusMsg
		ok   bool
	}{
		{"nil", nil, true},
		{"genesis justify", &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: 1, JustifyQC: GenesisQC()}}, true},
		{"justify below", &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: 5, JustifyQC: qc(4)}}, true},
		{"justify equal", &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: 5, JustifyQC: qc(5)}}, false},
		{"justify above", &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: 5, JustifyQC: qc(7)}}, false},
		{"view 0, genesis justify", &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: 0, JustifyQC: GenesisQC()}}, false},
		{"vote", &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: 5}}, true},
		{"decide", &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: 5, CommitQC: qc(5)}}, true},
	} {
		if err := checkConsensusMsgJustify(c.msg); (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// The consensus topic validator rejects the malformed proposal like any
// other field failure (Reject, counted as a decode failure), before the
// age and own-message rules: a late copy is not Ignored and the node's own
// copy is not accepted. The engine's mode does not matter.
func TestConsensusTopicValidatorRejectsJustifyNotBelowView(t *testing.T) {
	for _, p1 := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		e, _ := newTestEngine(t, setup, 0)
		if p1 {
			e.SetProfile1(setup.vs)
		}
		const current = ViewNumber(20)
		e.mu.Lock()
		if err := e.advanceToView(current); err != nil {
			e.mu.Unlock()
			t.Fatal(err)
		}
		e.mu.Unlock()
		s := vtfService(t, e)
		late := make(chan lateGossip, 4)
		val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, late)
		ctx := context.Background()
		sig := make([]byte, 96)
		prop := func(view, justify ViewNumber) *ConsensusMsg {
			q := vtfFullQC(setup, justify)
			if justify == 0 {
				q = GenesisQC()
			}
			return &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: q}}
		}
		for _, c := range []struct {
			name          string
			view, justify ViewNumber
			local         bool
			want          pubsub.ValidationResult
		}{
			{"current, justify == view", current, current, false, pubsub.ValidationReject},
			{"current, justify > view", current, current + 2, false, pubsub.ValidationReject},
			{"future, justify == view", current + 3, current + 3, false, pubsub.ValidationReject},
			{"late, justify > view", current - 2, current, false, pubsub.ValidationReject},
			{"own, justify == view", current, current, true, pubsub.ValidationReject},
			{"current, justify below", current, current - 1, false, pubsub.ValidationAccept},
			{"late, justify below", current - 2, current - 3, false, pubsub.ValidationIgnore},
		} {
			before := s.decodeFailures.Load()
			r := val(ctx, "p", vtfPubsubMsg(vtfGossip(t, prop(c.view, c.justify)), c.local))
			if r != c.want {
				t.Errorf("p1=%v %s: %v, want %v", p1, c.name, r, c.want)
			}
			counted := s.decodeFailures.Load() - before
			if want := uint64(0); c.want == pubsub.ValidationReject {
				if counted != 1 {
					t.Errorf("p1=%v %s: %d decode failures counted, want 1", p1, c.name, counted)
				}
			} else if counted != want {
				t.Errorf("p1=%v %s: %d decode failures counted, want 0", p1, c.name, counted)
			}
		}
		if len(late) != 1 { // only the well-formed late proposal
			t.Errorf("p1=%v: %d late messages queued, want 1", p1, len(late))
		}
	}
}

// Every Service ingress that reaches the engine (gossip without the topic
// validator, the Rotor stream, the late-gossip loop) funnels through
// processConsensusMsg, which drops the malformed proposal before the engine
// sees it: no view or proposal change, a decode failure counted.
func TestProcessConsensusMsgDropsJustifyNotBelowView(t *testing.T) {
	for _, p1 := range []bool{true, false} {
		for _, via := range []string{"gossip", "rotor"} {
			setup := newTestSetup(t, 4)
			e, _ := newTestEngine(t, setup, 0)
			if p1 {
				e.EnableH2V4(p1TestIdentity)
				e.SetProfile1(setup.vs)
			}
			const v = ViewNumber(5)
			e.mu.Lock()
			if err := e.advanceToView(v); err != nil {
				e.mu.Unlock()
				t.Fatal(err)
			}
			e.mu.Unlock()
			s := vtfService(t, e)
			blk := types.Hash{0x5B}
			msg := e.voteSigningMessage(v+2, blk)
			qc := p1QC(t, setup.keys, setup.vs, v+2, blk, msg, 1, 2, 3)
			leader := int(e.LeaderForView(v, setup.vs))
			prop := &Proposal{View: v, BlockHash: types.Hash{0x5C}, JustifyQC: qc, Proposer: ValidatorIndex(leader),
				Signature: setup.keys[leader].Sign(e.proposalSigningMessage(v, types.Hash{0x5C})).Marshal()}
			before := s.decodeFailures.Load()
			s.processGossipMessage(vtfGossip(t, &ConsensusMsg{Type: MsgProposal, Payload: prop}), &encoder.SszNetworkEncoder{}, "p", time.Time{}, via)
			if got := s.decodeFailures.Load() - before; got != 1 {
				t.Errorf("p1=%v via %s: %d decode failures, want 1", p1, via, got)
			}
			if cur := e.CurrentView(); cur != v {
				t.Errorf("p1=%v via %s: view %d, want %d", p1, via, cur, v)
			}
			e.mu.Lock()
			_, recorded := e.pendingProposals[v]
			e.mu.Unlock()
			if recorded {
				t.Errorf("p1=%v via %s: proposal recorded", p1, via)
			}
		}
	}
}

// The proposal rule leaves the header rules as they are: on profile 1 a
// header QC must be below the header view (unchanged); the legacy
// VerifyHeader still accepts a header QC AT the header's view (the header
// view is the build view; stored history keeps verifying) and refuses one
// above it.
func TestJustifyViewHeaderRulesUnchanged(t *testing.T) {
	setup := newTestSetup(t, 4)

	h := &HotStuff{}
	hdr := &block.Header{Number: uint256.NewInt(2)}
	par := &block.Header{Number: uint256.NewInt(1)}
	const hv = ViewNumber(5)
	for _, c := range []ViewNumber{hv, hv + 2} {
		qc := &QuorumCertificate{View: c, BlockHash: types.Hash{0xC0}}
		if err := h.checkProfile1QC(nil, hdr, par, hv, qc, nil); err == nil {
			t.Errorf("profile 1: header view %d with QC view %d accepted", hv, c)
		}
	}

	cfg := &params.HotStuffConfig{BaseTimeout: 60000, MaxTimeout: 120000, Period: 3}
	lh := New(cfg, nil)
	lh.Authorize(setup.validators[0].Address, setup.keys[0])
	if err := lh.InitEngine(setup.validators, setup.f); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		qcView ViewNumber
		ok     bool
	}{{1, true}, {3, false}} {
		qc := p1QC(t, setup.keys, setup.vs, c.qcView, types.Hash{0xC0}, SigningMessage(c.qcView, types.Hash{0xC0}), 0, 1, 2)
		extra, err := BuildHeaderExtra(1, &qc)
		if err != nil {
			t.Fatal(err)
		}
		parent := &block.Header{Number: uint256.NewInt(0), Time: 1000}
		child := &block.Header{Number: uint256.NewInt(1), ParentHash: parent.Hash(), Time: 1003, Extra: extra}
		chain := newMockChainReader()
		chain.headers[0] = parent
		err = lh.VerifyHeader(chain, child, true)
		if (err == nil) != c.ok {
			t.Errorf("legacy: header view 1, QC view %d: err %v, want ok=%v", c.qcView, err, c.ok)
		}
	}
}

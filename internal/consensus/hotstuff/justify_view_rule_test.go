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
// ProposalView justified by a QC for JustifyView, delivered to a receiver
// that has not seen the QC. The vector-row tests judge WantRejected (and,
// for a rejected row, no vote journalled and no proposal recorded);
// LockUnchanged and ViewUnchanged are carried for the shared vector, where
// rule A decides them (TestProposalJustifyViewRejectedQCPolicy): with a
// valid QC of view > the receiver's view the receiver enters qc.view + 1.
type justifyViewRow struct {
	Name          string
	ProposalView  ViewNumber
	JustifyView   ViewNumber
	WantRejected  bool
	LockUnchanged bool
	ViewUnchanged bool
}

// justifyViewRows: the two malformed rows the shared vector names, plus a
// well-formed control.
var justifyViewRows = []justifyViewRow{
	{Name: "justify == view", ProposalView: 5, JustifyView: 5, WantRejected: true},
	{Name: "justify > view", ProposalView: 5, JustifyView: 7, WantRejected: true},
	{Name: "justify < view (control)", ProposalView: 5, JustifyView: 4, WantRejected: false},
}

// jvOpts varies how a row is delivered.
type jvOpts struct {
	startView ViewNumber // receiver's view; the proposal view when 0
	badQC     bool       // the justify QC's aggregate does not verify
	badSig    bool       // the proposal is not signed by its proposer
	ingress   bool       // through the service ingress (Rotor stream) instead of the engine
	timeouts  uint32     // receiver's consecutive-timeout count before delivery
	// preCommit puts the receiver in the commit round of startView before
	// delivery: phase PreCommit, locked on the row's justify QC, as after
	// the PrepareQC for that view (the row's JustifyView must equal it).
	preCommit bool
	// importAfter reports the proposal's block imported (parent the
	// justify block) after a refused delivery, before the no-vote checks.
	importAfter bool
}

// jvOutcome is what a delivery did to view and lock.
type jvOutcome struct {
	viewBefore, viewAfter         ViewNumber
	lockBefore, lockAfter         QuorumCertificate
	phaseBefore, phaseAfter       Phase
	timeoutsBefore, timeoutsAfter uint32
	deliverErr                    error
}

// runJustifyViewRow delivers row's proposal in mode (p1, legacy, legacy2p)
// and checks rejected, no vote, no vote journalled and no proposal
// recorded; view and lock are returned for the rule-A test only.
func runJustifyViewRow(t *testing.T, mode string, row justifyViewRow, o jvOpts) jvOutcome {
	t.Helper()
	if o.startView == 0 {
		o.startView = row.ProposalView
	}
	setup := newTestSetup(t, 4)
	var (
		e        *ConsensusEngine
		out      chan EngineOutput
		voteMsg  func(ViewNumber, types.Hash) []byte
		propMsg  func(ViewNumber, types.Hash) []byte
		qcBlock  = types.Hash{0x5A, 0x01}
		propHash = types.Hash{0x5A, 0x02}
	)
	switch mode {
	case "p1":
		e, out = newP1Engine(t, setup, 0)
		voteMsg = func(v ViewNumber, h types.Hash) []byte { return H2V4VoteSigningMessage(p1TestIdentity, v, h) }
		propMsg = func(v ViewNumber, h types.Hash) []byte {
			return H2V4ProposalSigningMessage(p1TestIdentity, v, h, types.Hash{})
		}
	case "legacy", "legacy2p":
		e, out = newTestEngine(t, setup, 0)
		e.SetTwoPhaseVote(mode == "legacy2p")
		voteMsg, propMsg = SigningMessage, SigningMessage
	default:
		t.Fatalf("mode %q", mode)
	}
	journal := &pjRecorder{}
	e.SetVoteJournal(journal)
	e.mu.Lock()
	if err := e.advanceToView(o.startView); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.roundState.consecutiveTimeouts = o.timeouts
	e.mu.Unlock()
	drainOutputs(out)
	leader := int(e.LeaderForView(row.ProposalView, setup.vs))
	if leader == 0 {
		t.Fatal("receiver leads the view")
	}
	signed := voteMsg(row.JustifyView, qcBlock)
	if o.badQC {
		signed = voteMsg(row.JustifyView, types.Hash{0xBA, 0xD0}) // signed over another block
	}
	qc := p1QC(t, setup.keys, setup.vs, row.JustifyView, qcBlock, voteMsg(row.JustifyView, qcBlock), 1, 2, 3)
	if o.badQC {
		bad := p1QC(t, setup.keys, setup.vs, row.JustifyView, types.Hash{0xBA, 0xD0}, signed, 1, 2, 3)
		qc.AggregateSignature = bad.AggregateSignature
	}
	prop := &Proposal{View: row.ProposalView, BlockHash: propHash, JustifyQC: qc, Proposer: ValidatorIndex(leader),
		Signature: setup.keys[leader].Sign(propMsg(row.ProposalView, propHash)).Marshal()}
	if o.badSig {
		prop.Signature = setup.keys[0].Sign(propMsg(row.ProposalView, propHash)).Marshal()
	}

	if o.preCommit {
		if row.JustifyView != o.startView {
			t.Fatalf("preCommit needs the justify view %d to be the receiver's view %d", row.JustifyView, o.startView)
		}
		e.mu.Lock()
		e.roundState.EnterPreCommit()
		e.roundState.UpdateLockedQC(&qc)
		e.mu.Unlock()
	}

	e.mu.Lock()
	res := jvOutcome{lockBefore: e.roundState.LockedQC().Clone(), viewBefore: e.roundState.CurrentView(),
		phaseBefore: e.roundState.Phase(), timeoutsBefore: e.roundState.ConsecutiveTimeouts()}
	e.mu.Unlock()
	if o.ingress {
		s := vtfService(t, e)
		before := s.decodeFailures.Load()
		s.processGossipMessage(vtfGossip(t, &ConsensusMsg{Type: MsgProposal, Payload: prop}), &encoder.SszNetworkEncoder{}, "p", time.Time{}, "rotor")
		if row.WantRejected && s.decodeFailures.Load() != before+1 {
			t.Fatalf("ingress drop not counted")
		}
		if row.WantRejected {
			res.deliverErr = &InvalidQCError{View: row.ProposalView}
		}
	} else {
		res.deliverErr = p1Deliver(e, MsgProposal, prop)
	}
	_, rejected := res.deliverErr.(*InvalidQCError)
	if rejected != row.WantRejected {
		t.Fatalf("rejected %v (err %v), want %v", rejected, res.deliverErr, row.WantRejected)
	}
	if row.WantRejected {
		if o.importAfter {
			if mode == "p1" {
				e.noteProfile1HeaderView(propHash, row.ProposalView)
			}
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: propHash, ParentHash: qcBlock}); err != nil {
				t.Fatalf("import after the refused proposal: %v", err)
			}
		}
		outs := drainOutputs(out)
		if votes := pjVotes(outs); len(votes) != 0 {
			t.Fatalf("%d votes emitted", len(votes))
		}
		for _, o := range outs {
			if o.Message != nil && o.Message.Type == MsgCommitVote {
				t.Fatalf("commit vote emitted (view %d)", o.View)
			}
		}
		for _, st := range journal.states {
			if st.LastVotedView != 0 {
				t.Fatalf("vote journalled for view %d", st.LastVotedView)
			}
			if st.LastCommitVotedView != 0 {
				t.Fatalf("commit vote journalled for view %d", st.LastCommitVotedView)
			}
		}
		if e.roundState.HasVotedInView(row.ProposalView) {
			t.Fatalf("vote recorded for view %d", row.ProposalView)
		}
		e.mu.Lock()
		_, recorded := e.pendingProposals[row.ProposalView]
		e.mu.Unlock()
		if recorded {
			t.Fatalf("proposal recorded for view %d", row.ProposalView)
		}
	}
	res.lockAfter, res.viewAfter = e.LockedQC(), e.CurrentView()
	e.mu.Lock()
	res.phaseAfter, res.timeoutsAfter = e.roundState.Phase(), e.roundState.ConsecutiveTimeouts()
	e.mu.Unlock()
	return res
}

// The shared vector rows, one table per mode.
func TestProfile1ProposalJustifyBelowViewVectorRows(t *testing.T) {
	for _, row := range justifyViewRows {
		t.Run(row.Name, func(t *testing.T) { runJustifyViewRow(t, "p1", row, jvOpts{}) })
	}
}

func TestLegacyProposalJustifyBelowViewVectorRows(t *testing.T) {
	for _, row := range justifyViewRows {
		t.Run(row.Name, func(t *testing.T) { runJustifyViewRow(t, "legacy", row, jvOpts{}) })
	}
}

func TestLegacy2PProposalJustifyBelowViewVectorRows(t *testing.T) {
	for _, row := range justifyViewRows {
		t.Run(row.Name, func(t *testing.T) { runJustifyViewRow(t, "legacy2p", row, jvOpts{}) })
	}
}

// Rule A (jumpToRejectedProposalQC, proposal.go): the refused proposal is
// rejected with no vote, no vote journalled and no proposal recorded;
// then its justify QC, if it verifies, is a standalone QC that moves a
// receiver below its view to qc.view + 1 (qcViewJump, which resets the
// consecutive-timeout count c). A QC at or below the receiver's view
// raises the lock in place (rule A as amended by AM48: no jump, c kept). A
// QC that does not verify, a proposal its proposer did not sign and one
// dropped at the stateless ingress change nothing. The equal case includes a receiver in the commit round
// of v handed the public PrepareQC(v) wrapped in a proposal for v: it
// stays in v, in PreCommit, with its lock and c. This is the only test that asserts view and lock
// for a refused proposal.
func TestProposalJustifyViewRejectedQCPolicy(t *testing.T) {
	const v = ViewNumber(5)
	far := ViewNumber(1 + FutureViewWindow + 10)
	cases := []struct {
		name               string
		row                justifyViewRow
		o                  jvOpts
		wantView, wantLock ViewNumber
	}{
		{"QC v in v: lock in place", justifyViewRow{ProposalView: v, JustifyView: v, WantRejected: true}, jvOpts{}, v, v},
		{"QC v in v, PreCommit after PrepareQC(v): stays", justifyViewRow{ProposalView: v, JustifyView: v, WantRejected: true}, jvOpts{preCommit: true}, v, v},
		{"QC v+2 in v: enters v+3", justifyViewRow{ProposalView: v, JustifyView: v + 2, WantRejected: true}, jvOpts{}, v + 3, v + 2},
		{"QC v+2 in v-1: enters v+3", justifyViewRow{ProposalView: v, JustifyView: v + 2, WantRejected: true}, jvOpts{startView: v - 1}, v + 3, v + 2},
		{"QC v+2 beyond the window: enters v+3", justifyViewRow{ProposalView: far, JustifyView: far + 2, WantRejected: true}, jvOpts{startView: 1}, far + 3, far + 2},
		{"QC v+2 in v+2: lock in place", justifyViewRow{ProposalView: v, JustifyView: v + 2, WantRejected: true}, jvOpts{startView: v + 2}, v + 2, v + 2},
		{"QC v+2 in v+3: lock in place", justifyViewRow{ProposalView: v, JustifyView: v + 2, WantRejected: true}, jvOpts{startView: v + 3}, v + 3, v + 2},
		{"invalid QC v+2 in v: nothing", justifyViewRow{ProposalView: v, JustifyView: v + 2, WantRejected: true}, jvOpts{badQC: true}, v, 0},
		{"invalid QC v in v: nothing", justifyViewRow{ProposalView: v, JustifyView: v, WantRejected: true}, jvOpts{badQC: true}, v, 0},
		{"forged proposal, QC v+2 in v: nothing", justifyViewRow{ProposalView: v, JustifyView: v + 2, WantRejected: true}, jvOpts{badSig: true}, v, 0},
		{"forged proposal, QC v in v: nothing", justifyViewRow{ProposalView: v, JustifyView: v, WantRejected: true}, jvOpts{badSig: true}, v, 0},
		{"forged proposal, QC v+2 beyond the window: nothing", justifyViewRow{ProposalView: far, JustifyView: far + 2, WantRejected: true}, jvOpts{badSig: true, startView: 1}, 1, 0},
		{"ingress drop, QC v+2 in v: nothing", justifyViewRow{ProposalView: v, JustifyView: v + 2, WantRejected: true}, jvOpts{ingress: true}, v, 0},
		{"ingress drop, QC v in v: nothing", justifyViewRow{ProposalView: v, JustifyView: v, WantRejected: true}, jvOpts{ingress: true}, v, 0},
	}
	for _, mode := range []string{"p1", "legacy", "legacy2p"} {
		for _, c := range cases {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				o := c.o
				o.timeouts = 2
				res := runJustifyViewRow(t, mode, c.row, o)
				if res.viewAfter != c.wantView {
					t.Fatalf("view %d -> %d, want %d", res.viewBefore, res.viewAfter, c.wantView)
				}
				if res.lockAfter.View != c.wantLock {
					t.Fatalf("lock %d -> %d, want %d", res.lockBefore.View, res.lockAfter.View, c.wantLock)
				}
				if res.lockAfter.View > res.viewAfter {
					t.Fatalf("lock %d above the view %d (AM48 1.1)", res.lockAfter.View, res.viewAfter)
				}
				if res.viewAfter != res.viewBefore {
					if res.timeoutsAfter != 0 {
						t.Fatalf("view jumped but consecutive timeouts %d, want reset", res.timeoutsAfter)
					}
					return
				}
				if res.timeoutsAfter != res.timeoutsBefore {
					t.Fatalf("consecutive timeouts %d -> %d, want unchanged", res.timeoutsBefore, res.timeoutsAfter)
				}
				if res.phaseAfter != res.phaseBefore {
					t.Fatalf("phase %v -> %v, want unchanged", res.phaseBefore, res.phaseAfter)
				}
			})
		}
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
			e.EnableH2V4(p1TestIdentity)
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
		prop := func(view, justify ViewNumber) *ConsensusMsg {
			hash := types.Hash{0x11}
			q := p1QC(t, setup.keys, setup.vs, justify, hash, e.voteSigningMessage(justify, hash), 0, 1, 2)
			if justify == 0 {
				q = GenesisQC()
			}
			return &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: view, Proposer: 1, JustifyQC: q,
				Signature: setup.keys[1].Sign(e.proposalSigningMessage(view, types.Hash{})).Marshal()}}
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

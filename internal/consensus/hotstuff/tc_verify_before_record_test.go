// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A TC piggybacked on a vote, commit vote or timeout that does not move the
// node's view is recorded as the highest TC only once it verifies: the
// highest TC is re-sent (HighTC on votes, commit votes and timeouts, view
// reports) and, on profile 1, journalled as EntryTC, and a node never
// forwards or persists a certificate it has not verified.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

const (
	tcvAtView = 10 // the node's view
	tcvTCView = 7  // a TC below it: viewAfterTC(7) <= 10, not advancing
)

// tcvNode is validator 0 at view tcvAtView, journalling into a db-backed
// service (profile 1 when p1), with no highest TC.
func tcvNode(t *testing.T, setup *testSetup, p1 bool) (*Service, *ConsensusEngine, chan EngineOutput) {
	t.Helper()
	base, _ := newTestServiceWithDB(t, setup)
	if p1 {
		if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
			return SaveConsensusState(tx, &ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
		}); err != nil {
			t.Fatal(err)
		}
	}
	s, e, out := e7aService(t, setup, base)
	if p1 {
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(setup.vs)
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
	}
	e7aAdvance(t, e, tcvAtView)
	signedUpTo(e, tcvTCView)
	drainOutputs(out)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.roundState.HighestTC() != nil {
		t.Fatal("fresh node holds a TC")
	}
	if got := e.viewAfterTC(tcvTCView); got > tcvAtView {
		t.Fatalf("TC(%d) advances the node to %d", tcvTCView, got)
	}
	return base, e, out
}

// tcvSign is a TC for view signed by keys[signers[i]] over msg, with the
// bitmap naming bitmap (signers when nil) and a genesis high QC.
func tcvSign(t *testing.T, setup *testSetup, view ViewNumber, msg []byte, signers, bitmap []int) *TimeoutCertificate {
	t.Helper()
	if bitmap == nil {
		bitmap = signers
	}
	col := NewTimeoutCollector(view, setup.vs.Len())
	for _, i := range signers {
		if err := col.AddVerifiedTimeout(ValidatorIndex(i), setup.keys[i].Sign(msg), GenesisQC()); err != nil {
			t.Fatal(err)
		}
	}
	tc, err := col.BuildTCWithMessages(setup.vs, msg, func(*QuorumCertificate) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	tc.Signers = make([]bool, setup.vs.Len())
	for _, i := range bitmap {
		tc.Signers[i] = true
	}
	return tc
}

// tcvInvalid lists TCs for tcvTCView that fail verification on e.
func tcvInvalid(t *testing.T, setup *testSetup, e *ConsensusEngine, p1 bool) map[string]*TimeoutCertificate {
	t.Helper()
	msg := e.timeoutSigningMessage(tcvTCView)
	q := []int{0, 1, 2}

	badAgg := tcvSign(t, setup, tcvTCView, msg, q, nil)
	badAgg.AggregateSignature = tcvSign(t, setup, tcvTCView-1, e.timeoutSigningMessage(tcvTCView-1), q, nil).AggregateSignature

	wide := tcvSign(t, setup, tcvTCView, msg, q, nil)
	wide.Signers = append(wide.Signers, false)

	otherDomain := TimeoutSigningMessage(tcvTCView)
	if !p1 {
		otherDomain = H2V4TimeoutSigningMessage(p1TestIdentity, tcvTCView)
	}
	return map[string]*TimeoutCertificate{
		"bad-aggregate": badAgg,
		"wrong-width":   wide,
		"wrong-signers": tcvSign(t, setup, tcvTCView, msg, q, []int{1, 2, 3}),
		"wrong-domain":  tcvSign(t, setup, tcvTCView, otherDomain, q, nil),
	}
}

// tcvCarriers wraps tc as the HighTC of a vote, a commit vote and a timeout
// for the node's view, each validly signed by member 1, so only the TC
// decides.
func tcvCarriers(setup *testSetup, e *ConsensusEngine, tc *TimeoutCertificate) map[string]ConsensusMsg {
	h := types.Hash{0xAB}
	voteSig := setup.keys[1].Sign(e.voteSigningMessage(tcvAtView, h)).Marshal()
	commitSig := setup.keys[1].Sign(e.commitSigningMessage(tcvAtView, h)).Marshal()
	return map[string]ConsensusMsg{
		"vote":       {Type: MsgVote, Payload: &Vote{View: tcvAtView, BlockHash: h, Voter: 1, Signature: voteSig, HighTC: tc}},
		"commitvote": {Type: MsgCommitVote, Payload: &CommitVote{View: tcvAtView, BlockHash: h, Voter: 1, Signature: commitSig, HighTC: tc}},
		"timeout": {Type: MsgTimeout, Payload: &TimeoutMessage{View: tcvAtView, HighQC: GenesisQC(), Sender: 1,
			Signature: setup.keys[1].Sign(e.timeoutSigningMessage(tcvAtView)).Marshal(), HighTC: tc}},
	}
}

// tcvCheck checks what the node holds and sends after the carrier: the highest
// TC, the HighTC of a Round-1 vote, a commit vote and its own Timeout, the
// view-report TC candidate, and the journalled EntryTC read back from the
// store. wantView 0 means none anywhere.
func tcvCheck(t *testing.T, base *Service, e *ConsensusEngine, out chan EngineOutput, p1 bool, wantView ViewNumber) {
	t.Helper()
	view := func(tc *TimeoutCertificate) ViewNumber {
		if tc == nil {
			return 0
		}
		return tc.View
	}

	e.mu.Lock()
	held := view(e.roundState.HighestTC())
	var reported ViewNumber
	if p1 {
		for _, c := range e.viewReportCandidatesLocked(false) {
			if c.kind == ViewReportKindTC {
				reported = c.view
			}
		}
	}
	err := e.sendVote(tcvAtView, types.Hash{0xCD})
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if held != wantView {
		t.Fatalf("highest TC view %d, want %d", held, wantView)
	}
	if p1 && reported != wantView {
		t.Fatalf("view report TC view %d, want %d", reported, wantView)
	}
	v := findVote(drainOutputs(out))
	if v == nil {
		t.Fatal("no Round-1 vote sent")
	}
	if got := view(v.HighTC); got != wantView {
		t.Fatalf("vote HighTC view %d, want %d", got, wantView)
	}

	// sendCommitVote (proposal.go) fills HighTC from the same field.
	cv := &CommitVote{HighTC: e.roundState.HighestTC()}
	if got := view(cv.HighTC); got != wantView {
		t.Fatalf("commit vote HighTC view %d, want %d", got, wantView)
	}

	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	var sent *TimeoutMessage
	for _, o := range drainOutputs(out) {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
			sent = o.Message.Payload.(*TimeoutMessage)
		}
	}
	if sent == nil {
		t.Fatal("no own Timeout broadcast")
	}
	if got := view(sent.HighTC); got != wantView {
		t.Fatalf("own Timeout HighTC view %d, want %d", got, wantView)
	}

	// The Timeout was journalled; read the record back from the store.
	st := am43Load(t, base)
	if st == nil || st.HighestTimeoutView != tcvAtView {
		t.Fatalf("own Timeout not journalled: %+v", st)
	}
	want := wantView
	if !p1 {
		want = 0 // EntryTC is a profile-1 record
	}
	if got := view(st.EntryTC); got != want {
		t.Fatalf("journalled EntryTC view %d, want %d", got, want)
	}
}

// An invalid TC below the node's view, on any carrier, is not recorded, not
// re-sent on any path and not journalled.
func TestNonAdvancingInvalidTCNotRecorded(t *testing.T) {
	for _, p1 := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		_, probe, _ := tcvNode(t, setup, p1)
		for name, tc := range tcvInvalid(t, setup, probe, p1) {
			probe.mu.Lock()
			err := probe.verifySyncInfoTC(tc)
			probe.mu.Unlock()
			if err == nil {
				t.Fatalf("p1=%v %s: TC verifies", p1, name)
			}
			for carrier, msg := range tcvCarriers(setup, probe, tc) {
				t.Run(name+"/"+carrier, func(t *testing.T) {
					base, e, out := tcvNode(t, setup, p1)
					_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg})
					if got := e.roundState.CurrentView(); got != tcvAtView {
						t.Fatalf("view moved to %d", got)
					}
					drainOutputs(out)
					tcvCheck(t, base, e, out, p1, 0)
				})
			}
		}
	}
}

// A valid TC below the node's view but above its highest TC is recorded,
// re-sent and journalled, as before: the node keeps propagating the freshest
// TC it knows. A valid lower one does not replace it.
func TestNonAdvancingValidTCRecorded(t *testing.T) {
	for _, p1 := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		_, probe, _ := tcvNode(t, setup, p1)
		tc := tcvSign(t, setup, tcvTCView, probe.timeoutSigningMessage(tcvTCView), []int{0, 1, 2}, nil)
		lower := tcvSign(t, setup, tcvTCView-2, probe.timeoutSigningMessage(tcvTCView-2), []int{1, 2, 3}, nil)
		for carrier, msg := range tcvCarriers(setup, probe, tc) {
			t.Run(carrier, func(t *testing.T) {
				base, e, out := tcvNode(t, setup, p1)
				_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg})
				for _, m := range tcvCarriers(setup, e, lower) {
					_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: m})
					break
				}
				if got := e.roundState.CurrentView(); got != tcvAtView {
					t.Fatalf("view moved to %d", got)
				}
				drainOutputs(out)
				tcvCheck(t, base, e, out, p1, tcvTCView)
			})
		}
	}
}

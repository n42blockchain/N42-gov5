// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"reflect"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// vcAsker is profile-1 validator 3 in view v (genesis lock).
func vcAsker(t *testing.T, setup *testSetup, v ViewNumber) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	e, ch := newP1Engine(t, setup, 3)
	e7aAdvance(t, e, v)
	drainOutputs(ch)
	return e, ch
}

func vcTCBody(t *testing.T, tc TimeoutCertificate) []byte {
	t.Helper()
	b, err := encodeTC(&tc)
	if err != nil {
		t.Fatal(err)
	}
	return (&ViewCert{Kind: ViewReportKindTC, Cert: b}).Encode()
}

func vcQCBody(t *testing.T, kind byte, qc QuorumCertificate) []byte {
	t.Helper()
	b, err := EncodeQC(&qc)
	if err != nil {
		t.Fatal(err)
	}
	return (&ViewCert{Kind: kind, Cert: b}).Encode()
}

// vcState is what the receipt may change: the view, the lock, the highest TC.
type vcState struct {
	View   ViewNumber
	Lock   QuorumCertificate
	HighTC ViewNumber
}

func vcSnapshot(e *ConsensusEngine) vcState {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := vcState{View: e.roundState.CurrentView(), Lock: e.roundState.LockedQC().Clone()}
	if tc := e.roundState.HighestTC(); tc != nil {
		s.HighTC = tc.View
	}
	return s
}

func vcOutputTypes(outs []EngineOutput) []EngineOutputType {
	var ts []EngineOutputType
	for _, o := range outs {
		ts = append(ts, o.Type)
	}
	return ts
}

// vcNoSigned fails on any message the engine sent: the receipt itself never
// signs a vote, a proposal or a Timeout.
func vcNoSigned(t *testing.T, name string, outs []EngineOutput) {
	t.Helper()
	for _, o := range outs {
		if o.Type == OutputBroadcast || o.Type == OutputSendToValidator {
			t.Fatalf("%s: the receipt sent message type %d", name, o.Message.Type)
		}
	}
}

// A valid TC reply moves the asker exactly as the same TC piggybacked on a
// gossiped message (SyncInfo) does: same view, lock, highest TC, outputs.
func TestViewCertTCReplyMatchesGossip(t *testing.T) {
	setup := newTestSetup(t, 4)
	const v ViewNumber = 5
	qc4 := p1VoteQC(t, setup, p1TestIdentity, 4, types.Hash{0x04})
	tc := p1TC(t, setup, v, qc4)

	gossip, gch := vcAsker(t, setup, v)
	// A stale (validly signed) vote carrying the TC: only the SyncInfo path
	// acts on it.
	if err := gossip.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgVote,
		Payload: &Vote{View: 1, Voter: 0, Signature: setup.keys[0].Sign(gossip.voteSigningMessage(1, types.Hash{})).Marshal(), HighTC: &tc}}}); err != nil {
		t.Fatal(err)
	}
	direct, dch := vcAsker(t, setup, v)
	r, err := direct.AcceptViewCert(vcTCBody(t, tc), v)
	if err != nil {
		t.Fatalf("valid TC reply refused: %v", err)
	}
	if r.Kind != ViewReportKindTC || r.CertView != v || r.From != v || r.To != v+1 || r.Enter != v+1 {
		t.Fatalf("receipt %+v", r)
	}
	gs, ds := vcSnapshot(gossip), vcSnapshot(direct)
	if gs.View != v+1 || gs.Lock.View != 4 || gs.HighTC != v {
		t.Fatalf("gossip path state %+v", gs)
	}
	if !reflect.DeepEqual(gs, ds) {
		t.Fatalf("view_cert state %+v, gossip %+v", ds, gs)
	}
	gout, dout := drainOutputs(gch), drainOutputs(dch)
	if !reflect.DeepEqual(vcOutputTypes(gout), vcOutputTypes(dout)) {
		t.Fatalf("outputs differ: view_cert %v, gossip %v", vcOutputTypes(dout), vcOutputTypes(gout))
	}
	vcNoSigned(t, "TC", dout)
}

// A QC reply moves the asker as a gossiped QC view jump does (a PrepareQC
// beyond the future window: tryQCViewJump).
func TestViewCertQCReplyMatchesGossip(t *testing.T) {
	setup := newTestSetup(t, 4)
	const v ViewNumber = 5
	w := v + FutureViewWindow + 10
	h := types.Hash{0xEE}
	qc := p1VoteQC(t, setup, p1TestIdentity, w, h)

	gossip, gch := vcAsker(t, setup, v)
	if err := gossip.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgPrepareQC,
		Payload: &PrepareQCMsg{View: w, BlockHash: h, QC: qc}}}); err != nil {
		t.Fatal(err)
	}
	direct, dch := vcAsker(t, setup, v)
	r, err := direct.AcceptViewCert(vcQCBody(t, ViewReportKindQCVote, qc), v)
	if err != nil || r.To != w+1 {
		t.Fatalf("valid QC reply: %+v %v", r, err)
	}
	gs, ds := vcSnapshot(gossip), vcSnapshot(direct)
	if gs.View != w+1 || gs.Lock.View != w {
		t.Fatalf("gossip path state %+v", gs)
	}
	if !reflect.DeepEqual(gs, ds) {
		t.Fatalf("view_cert state %+v, gossip %+v", ds, gs)
	}
	gout, dout := drainOutputs(gch), drainOutputs(dch)
	if !reflect.DeepEqual(vcOutputTypes(gout), vcOutputTypes(dout)) {
		t.Fatalf("outputs differ: view_cert %v, gossip %v", vcOutputTypes(dout), vcOutputTypes(gout))
	}
	vcNoSigned(t, "QC", dout)

	// Kind 2: a Commit QC within the window still jumps (no carrier to buffer).
	cm := p1CommitQC(t, setup, p1TestIdentity, v+3, types.Hash{0x33})
	e, ch := vcAsker(t, setup, v)
	if r, err := e.AcceptViewCert(vcQCBody(t, ViewReportKindQCCommit, cm), v); err != nil || r.To != v+4 {
		t.Fatalf("commit QC reply: %+v %v", r, err)
	}
	if s := vcSnapshot(e); s.Lock.View != v+3 || s.Lock.BlockHash != cm.BlockHash {
		t.Fatalf("commit QC lock %+v", s.Lock)
	}
	vcNoSigned(t, "commit QC", drainOutputs(ch))
}

// A certificate that fails verification is refused for a penalty and
// changes nothing.
func TestViewCertForgedRefusedAndPenalized(t *testing.T) {
	setup := newTestSetup(t, 4)
	const v ViewNumber = 5
	qc4 := p1VoteQC(t, setup, p1TestIdentity, 4, types.Hash{0x04})
	forgedTC := p1TC(t, setup, v, qc4)
	forgedTC.View = v + 2 // aggregate over v
	badHigh := p1TC(t, setup, v, qc4)
	badHigh.HighQC.BlockHash = types.Hash{0x99} // high_qc does not verify
	voteAsCommit := p1VoteQC(t, setup, p1TestIdentity, v+3, types.Hash{0x33})
	forgedQC := p1VoteQC(t, setup, p1TestIdentity, v+3, types.Hash{0x33})
	forgedQC.BlockHash = types.Hash{0x34}

	for name, body := range map[string][]byte{
		"forged TC":        vcTCBody(t, forgedTC),
		"TC bad high_qc":   vcTCBody(t, badHigh),
		"vote QC kind 2":   vcQCBody(t, ViewReportKindQCCommit, voteAsCommit),
		"forged QC kind 1": vcQCBody(t, ViewReportKindQCVote, forgedQC),
		"unknown kind":     append([]byte{ViewReportKindJC}, vcTCBody(t, badHigh)[1:]...),
		// A Commit QC signed over zero, carried with another changes_hash:
		// H2-v4 signs the Commit domain over zero only.
		"commit QC non-zero changes_hash": func() []byte {
			cm := p1CommitQC(t, setup, p1TestIdentity, v+3, types.Hash{0x33})
			b, _ := EncodeQC(&cm)
			return (&ViewCert{Kind: ViewReportKindQCCommit, Changes: types.Hash{0x01}, Cert: b}).Encode()
		}(),
		"TC non-zero changes_hash": func() []byte {
			b := vcTCBody(t, p1TC(t, setup, v, qc4))
			b[1] = 0x01
			return b
		}(),
	} {
		e, ch := vcAsker(t, setup, v)
		before := vcSnapshot(e)
		_, err := e.AcceptViewCert(body, v)
		if err == nil || !ViewCertPenalizes(err) {
			t.Fatalf("%s: %v, want a penalised refusal", name, err)
		}
		if after := vcSnapshot(e); !reflect.DeepEqual(before, after) {
			t.Fatalf("%s: state changed %+v -> %+v", name, before, after)
		}
		if outs := drainOutputs(ch); len(outs) != 0 {
			t.Fatalf("%s: outputs %v", name, vcOutputTypes(outs))
		}
	}
}

// A reply with enter(cert) <= v is ignored without a penalty, forged or not.
func TestViewCertLowReplyIgnored(t *testing.T) {
	setup := newTestSetup(t, 4)
	const v ViewNumber = 5
	qc2 := p1VoteQC(t, setup, p1TestIdentity, 2, types.Hash{0x02})
	forged := p1TC(t, setup, 3, qc2)
	forged.View = 4 // aggregate over 3, enters 5
	for name, body := range map[string][]byte{
		"TC(3)":         vcTCBody(t, p1TC(t, setup, 3, qc2)),
		"QC(4) enter v": vcQCBody(t, ViewReportKindQCVote, p1VoteQC(t, setup, p1TestIdentity, 4, types.Hash{0x04})),
		"forged TC(4)":  vcTCBody(t, forged),
	} {
		e, ch := vcAsker(t, setup, v)
		before := vcSnapshot(e)
		_, err := e.AcceptViewCert(body, v)
		if !errors.Is(err, ErrViewCertLow) || ViewCertPenalizes(err) {
			t.Fatalf("%s: %v, want an unpenalised low refusal", name, err)
		}
		if after := vcSnapshot(e); !reflect.DeepEqual(before, after) {
			t.Fatalf("%s: state changed %+v -> %+v", name, before, after)
		}
		if outs := drainOutputs(ch); len(outs) != 0 {
			t.Fatalf("%s: outputs %v", name, vcOutputTypes(outs))
		}
	}
	// Late: asked for v, but the view already moved past enter(cert).
	e, _ := vcAsker(t, setup, v)
	e7aAdvance(t, e, v+3)
	if _, err := e.AcceptViewCert(vcTCBody(t, p1TC(t, setup, v, qc2)), v); !errors.Is(err, ErrViewCertLow) {
		t.Fatalf("late reply: %v", err)
	}
}

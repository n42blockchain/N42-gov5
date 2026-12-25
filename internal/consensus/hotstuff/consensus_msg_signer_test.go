// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 transport: the signer index is a committee-dependent check (n42-52
// ruling 2026-12-09). The receiver runs the stateless (AM36) checks first,
// then the committee lookup for the message's view, and only then the
// signer-index check against that committee.

package hotstuff

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
)

// v13Envelope re-encodes msg under the V13 chain identity.
func v13Envelope(t *testing.T, v *v13File, msg *ConsensusMsg) []byte {
	t.Helper()
	var g types.Hash
	copy(g[:], unhex(t, v.GenesisHash))
	env, err := EncodeH2V4Envelope(H2V4Envelope{Identity: H2V4ChainIdentity{ChainID: v.ChainID, GenesisHash: g}, Message: msg})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// v13Timeout decodes V13's valid Timeout so a test can change one field.
func v13Timeout(t *testing.T, v *v13File) *TimeoutMessage {
	t.Helper()
	var g types.Hash
	copy(g[:], unhex(t, v.GenesisHash))
	env, err := DecodeH2V4Envelope(unhex(t, v.Messages["timeout"].Envelope), H2V4ChainIdentity{ChainID: v.ChainID, GenesisHash: g})
	if err != nil {
		t.Fatal(err)
	}
	return env.Message.Payload.(*TimeoutMessage)
}

func v13TimeoutWithSender(t *testing.T, v *v13File, sender ValidatorIndex) []byte {
	t.Helper()
	to := v13Timeout(t, v)
	to.Sender = sender
	return v13Envelope(t, v, &ConsensusMsg{Type: MsgTimeout, Payload: to})
}

func truncated(env []byte) []byte { return append([]byte(nil), env[:len(env)-7]...) }

// A well-formed Timeout from sender 0xFFFFFFFF: with no committee for its
// view the answer is 2 (no BLS, no lookup of the sender in any set); with
// the committee known it is 1.
func TestConsensusMsgSignerAfterCommitteeLookup(t *testing.T) {
	v := loadV13(t)
	env := v13TimeoutWithSender(t, v, 0xFFFFFFFF)
	t0 := time.Unix(1_800_000_000, 0)

	t.Run("committee unknown", func(t *testing.T) {
		s, _, out := v13Service(t, v)
		committee, verify := countConsensusMsgHooks(t)
		consensusMsgCommitteeKnown = func(*ConsensusEngine, ViewNumber) bool {
			committee.Add(1)
			return false
		}
		if got := s.handleConsensusMsgAt(env, "A", t0); got != consensusMsgRateLimited {
			t.Fatalf("answer %d, want 2", got)
		}
		// Looked up twice: for the limiter's key and for the answer.
		if committee.Load() != 2 || verify.Load() != 0 || limiterTotal(s) != 1 || !s.passed.empty() {
			t.Fatalf("committee %d verify %d entries %d", committee.Load(), verify.Load(), limiterTotal(s))
		}
		noOutput(t, out)
	})

	t.Run("committee known", func(t *testing.T) {
		s, _, out := v13Service(t, v)
		committee, verify := countConsensusMsgHooks(t)
		if got := s.handleConsensusMsgAt(env, "A", t0); got != consensusMsgInvalid {
			t.Fatalf("answer %d, want 1", got)
		}
		if committee.Load() != 1 || verify.Load() != 0 {
			t.Fatalf("committee %d verify %d", committee.Load(), verify.Load())
		}
		noOutput(t, out)
	})

	t.Run("committee known, every verify slot in flight", func(t *testing.T) {
		s, _, out := v13Service(t, v)
		committee, verify := countConsensusMsgHooks(t)
		for i := 0; i < consensusMsgVerifyInFlight; i++ {
			s.consensusMsgVerifySlots <- struct{}{}
		}
		if got := s.handleConsensusMsgAt(env, "A", t0); got != consensusMsgInvalid {
			t.Fatalf("answer %d, want 1", got)
		}
		if committee.Load() != 1 || verify.Load() != 0 {
			t.Fatalf("committee %d verify %d", committee.Load(), verify.Load())
		}
		noOutput(t, out)
	})
}

// Stateless failures are 1 whatever the committee lookup would say, and
// the lookup is not reached.
func TestConsensusMsgStatelessBeforeCommittee(t *testing.T) {
	v := loadV13(t)
	env := unhex(t, v.Messages["timeout"].Envelope)
	t0 := time.Unix(1_800_000_000, 0)
	cases := map[string][]byte{
		"uncertifiable view":           withView(env, ^uint64(0)),
		"truncated":                    truncated(env),
		"truncated, sender 0xFFFFFFFF": truncated(v13TimeoutWithSender(t, v, 0xFFFFFFFF)),
	}
	for name, req := range cases {
		for _, known := range []bool{true, false} {
			s, _, _ := v13Service(t, v)
			committee, verify := countConsensusMsgHooks(t)
			consensusMsgCommitteeKnown = func(*ConsensusEngine, ViewNumber) bool {
				committee.Add(1)
				return known
			}
			if got := s.handleConsensusMsgAt(req, "A", t0); got != consensusMsgInvalid {
				t.Fatalf("%s, committee known %v: answer %d, want 1", name, known, got)
			}
			// A signer outside the committee needs the lookup before the decode,
			// for the limiter's key; the answer is the same.
			lookups := int32(0)
			if name == "truncated, sender 0xFFFFFFFF" {
				lookups = 1
			}
			if int32(committee.Load()) != lookups || verify.Load() != 0 {
				t.Fatalf("%s, committee known %v: committee %d verify %d", name, known, committee.Load(), verify.Load())
			}
			restoreConsensusMsgHooks()
		}
	}
}

// Profile 1 (the committee is always known): every answer equals main's
// (c5b165d6), recorded by running this list there, except the rows marked
// ruled, changed by two n42-52 rulings:
//   - item5: AM36 item 5 (a Proposal's justify QC view below its view, a
//     Decide's commit QC view equal to its view) is a stateless check for
//     every kind, so those malformed non-Timeouts answer 1 (as n42-26's
//     h2_fields_in_range);
//   - index: the signer index is judged only for a Timeout, so a
//     well-formed non-Timeout with an out-of-range index is 0 (2 when the
//     receiver is not ready);
//   - width: certificate bitmap width is committee-dependent: judged only
//     for a Timeout's HighQC once the committee is known (1), never for a
//     non-Timeout (0, or 2 when not ready).
func TestConsensusMsgProfile1AnswersUnchanged(t *testing.T) {
	v := loadV13(t)
	view := ViewNumber(v.Messages["timeout"].View)
	sig := make([]byte, 96)
	sig[0] = 0xc0
	qcW := func(view ViewNumber, width int) QuorumCertificate {
		return QuorumCertificate{View: view, AggregateSignature: sig, Signers: make([]bool, width)}
	}
	qc := func(view ViewNumber) QuorumCertificate { return qcW(view, 4) }
	timeoutWith := func(f func(*TimeoutMessage)) func(*ConsensusEngine) []byte {
		return func(*ConsensusEngine) []byte {
			to := v13Timeout(t, v)
			f(to)
			return v13Envelope(t, v, &ConsensusMsg{Type: MsgTimeout, Payload: to})
		}
	}
	msg := func(typ ConsensusMsgType, p interface{}) func(*ConsensusEngine) []byte {
		return func(*ConsensusEngine) []byte { return v13Envelope(t, v, &ConsensusMsg{Type: typ, Payload: p}) }
	}
	raw := func(b []byte) func(*ConsensusEngine) []byte { return func(*ConsensusEngine) []byte { return b } }
	valid := unhex(t, v.Messages["timeout"].Envelope)
	// This node's own Timeout for the view (validator 0, its real key).
	own := func(e *ConsensusEngine) []byte {
		e.mu.Lock()
		e.roundState.RecordTimeoutView(view) // recorded before it is sent
		to := &TimeoutMessage{View: view, HighQC: e.roundState.LockedQC().Clone(), Sender: e.myIndex}
		to.Signature = e.secretKey.Sign(e.timeoutSigningMessage(view)).Marshal()
		e.mu.Unlock()
		return v13Envelope(t, v, &ConsensusMsg{Type: MsgTimeout, Payload: to})
	}
	badLeader := TimeoutCertificate{View: view - 1, AggregateSignature: sig, Signers: make([]bool, 4), HighQC: qc(view - 2)}
	type pre struct {
		peer peer.ID
		env  []byte
	}
	type step struct {
		name     string
		env      func(*ConsensusEngine) []byte
		pre      []pre // sent first, answers not checked
		notReady bool
		slots    int    // verify checks already in flight
		main     byte   // main's answer (c5b165d6)
		want     byte   // this branch's answer
		ruled    string // the ruling that changed main's answer
	}
	same := func(name string, env func(*ConsensusEngine) []byte, ans byte) step {
		return step{name: name, env: env, main: ans, want: ans}
	}
	steps := []step{
		same("timeout valid", raw(valid), 0),
		same("timeout corrupted signature", raw(unhex(t, v.Messages["timeout_corrupted_signature"].Envelope)), 1),
		same("timeout sender 0xFFFFFFFF", timeoutWith(func(to *TimeoutMessage) { to.Sender = 0xFFFFFFFF }), 1),
		same("timeout sender 4 (set size)", timeoutWith(func(to *TimeoutMessage) { to.Sender = 4 }), 1),
		same("timeout sender 0 (wrong key)", timeoutWith(func(to *TimeoutMessage) { to.Sender = 0 }), 1),
		same("timeout signature 95 bytes", timeoutWith(func(to *TimeoutMessage) { to.Signature = to.Signature[:95] }), 1),
		same("timeout view 2^64-1", raw(withView(valid, ^uint64(0))), 1),
		same("timeout truncated", raw(truncated(valid)), 1),
		same("timeout HighTC 2^64-1", timeoutWith(func(to *TimeoutMessage) {
			to.HighTC = &TimeoutCertificate{View: MaxCertView, AggregateSignature: sig, Signers: make([]bool, 4)}
		}), 1),
		same("timeout own (this node's)", own, 0),
		// A HighQC (or a TC's HighQC) not below the view is valid (ruling b).
		// The certificate in these two is false, so the message is refused whole.
		{name: "timeout HighQC view = view, false", env: timeoutWith(func(to *TimeoutMessage) { to.HighQC = qc(view) }), main: 0, want: 1, ruled: "certificate"},
		{name: "timeout HighQC width 3", env: timeoutWith(func(to *TimeoutMessage) { to.HighQC = qcW(view-1, 3) }), main: 0, want: 1, ruled: "width"},
		{name: "timeout HighQC width 3, not ready", env: timeoutWith(func(to *TimeoutMessage) { to.HighQC = qcW(view-1, 3) }), notReady: true, main: 2, want: 2},
		{name: "timeout HighQC view > view, false", env: timeoutWith(func(to *TimeoutMessage) { to.HighQC = qc(view + 5) }), main: 0, want: 1, ruled: "certificate"},
		same("timeout HighTC with HighQC view = TC view", timeoutWith(func(to *TimeoutMessage) {
			to.HighTC = &TimeoutCertificate{View: view - 1, AggregateSignature: sig, Signers: make([]bool, 4), HighQC: qc(view - 1)}
		}), 0),
		{name: "timeout duplicate, same peer", env: raw(valid), pre: []pre{{"A", valid}}, main: 2, want: 2},
		{name: "timeout duplicate, other peer", env: raw(valid), pre: []pre{{"B", valid}}, main: 0, want: 0},
		{name: "timeout sender 0xFFFFFFFF, not ready", env: timeoutWith(func(to *TimeoutMessage) { to.Sender = 0xFFFFFFFF }), notReady: true, main: 1, want: 1},
		{name: "timeout valid, not ready", env: raw(valid), notReady: true, main: 2, want: 2},
		{name: "timeout sender 0xFFFFFFFF, no verify slot", env: timeoutWith(func(to *TimeoutMessage) { to.Sender = 0xFFFFFFFF }), slots: consensusMsgVerifyInFlight, main: 1, want: 1},
		{name: "timeout valid, no verify slot", env: raw(valid), slots: consensusMsgVerifyInFlight, main: 2, want: 2},
		same("vote voter 1", msg(MsgVote, &Vote{View: view, Voter: 1, Signature: sig}), 0),
		{name: "vote voter 0xFFFFFFFF", env: msg(MsgVote, &Vote{View: view, Voter: 0xFFFFFFFF, Signature: sig}), main: 1, want: 0, ruled: "index"},
		same("vote signature 95 bytes", msg(MsgVote, &Vote{View: view, Voter: 1, Signature: sig[:95]}), 1),
		{name: "vote voter 1, not ready", env: msg(MsgVote, &Vote{View: view, Voter: 1, Signature: sig}), notReady: true, main: 2, want: 2},
		{name: "vote voter 0xFFFFFFFF, not ready", env: msg(MsgVote, &Vote{View: view, Voter: 0xFFFFFFFF, Signature: sig}), notReady: true, main: 1, want: 2, ruled: "index"},
		{name: "commit vote voter 4", env: msg(MsgCommitVote, &CommitVote{View: view, Voter: 4, Signature: sig}), main: 1, want: 0, ruled: "index"},
		{name: "proposal proposer 0xFFFFFFFF", env: msg(MsgProposal, &Proposal{View: view, Proposer: 0xFFFFFFFF, Signature: sig, JustifyQC: qc(view - 1)}), main: 1, want: 0, ruled: "index"},
		same("proposal proposer 1", msg(MsgProposal, &Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qc(view - 1)}), 0),
		{name: "proposal justify width 3", env: msg(MsgProposal, &Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qcW(view-1, 3)}), main: 1, want: 0, ruled: "width"},
		{name: "proposal justify width 3, not ready", env: msg(MsgProposal, &Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qcW(view-1, 3)}), notReady: true, main: 1, want: 2, ruled: "width"},
		{name: "proposal justify = view", env: msg(MsgProposal, &Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qc(view)}), main: 0, want: 1, ruled: "item5"},
		{name: "proposal justify > view", env: msg(MsgProposal, &Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qc(view + 1)}), main: 0, want: 1, ruled: "item5"},
		{name: "proposal justify = view, not ready", env: msg(MsgProposal, &Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qc(view)}), notReady: true, main: 2, want: 1, ruled: "item5"},
		{name: "new view leader 0xFFFFFFFF", env: msg(MsgNewView, &NewViewMsg{View: view, Leader: 0xFFFFFFFF, Signature: sig, TimeoutCert: badLeader}), main: 1, want: 0, ruled: "index"},
		same("new view leader 1", msg(MsgNewView, &NewViewMsg{View: view, Leader: 1, Signature: sig, TimeoutCert: badLeader}), 0),
		{name: "new view TC width 3", env: msg(MsgNewView, &NewViewMsg{View: view, Leader: 1, Signature: sig, TimeoutCert: TimeoutCertificate{View: view - 1, AggregateSignature: sig, Signers: make([]bool, 3), HighQC: qc(view - 2)}}), main: 1, want: 0, ruled: "width"},
		{name: "decide qc view != view", env: msg(MsgDecide, &Decide{View: view, CommitQC: qc(view - 1)}), main: 0, want: 1, ruled: "item5"},
		same("decide", msg(MsgDecide, &Decide{View: view, CommitQC: qc(view)}), 0),
		{name: "prepare qc width 3", env: msg(MsgPrepareQC, &PrepareQCMsg{View: view, QC: qcW(view, 3)}), main: 1, want: 0, ruled: "width"},
		{name: "decide qc width 3", env: msg(MsgDecide, &Decide{View: view, CommitQC: qcW(view, 3)}), main: 1, want: 0, ruled: "width"},
		same("prepare qc", msg(MsgPrepareQC, &PrepareQCMsg{View: view, QC: qc(view)}), 0),
	}
	t0 := time.Unix(1_800_000_000, 0)
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			if (st.ruled != "") != (st.main != st.want) {
				t.Fatalf("row marks ruling %q but main %d, want %d", st.ruled, st.main, st.want)
			}
			s, e, _ := v13Service(t, v)
			if e.p1SetHint.Load() == nil {
				t.Fatal("not a profile-1 receiver")
			}
			env := st.env(e)
			for _, p := range st.pre {
				s.handleConsensusMsgAt(p.env, p.peer, t0)
			}
			for i := 0; i < st.slots; i++ {
				s.consensusMsgVerifySlots <- struct{}{}
			}
			if st.notReady {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				s.ctx = ctx
			}
			if got := s.handleConsensusMsgAt(env, peer.ID("A"), t0.Add(time.Millisecond)); got != st.want {
				t.Fatalf("answer %d, want %d (main answered %d)", got, st.want, st.main)
			}
		})
	}
}

// Ruling (3): every kind goes through the rate limit, decode and the
// stateless checks; only a well-formed non-Timeout is then dropped with 0,
// without the committee lookup, a verify slot, BLS or the engine.
func TestConsensusMsgNonTimeoutKinds(t *testing.T) {
	v := loadV13(t)
	view := ViewNumber(v.Messages["timeout"].View)
	sig := make([]byte, 96)
	sig[0] = 0xc0
	qc := func(view ViewNumber) QuorumCertificate {
		return QuorumCertificate{View: view, AggregateSignature: sig, Signers: make([]bool, 4)}
	}
	tc := func(view ViewNumber) *TimeoutCertificate {
		return &TimeoutCertificate{View: view, AggregateSignature: sig, Signers: make([]bool, 4), HighQC: qc(view - 1)}
	}
	if view < 3 {
		t.Fatal("V13 view too low")
	}
	kinds := []struct {
		name            string
		typ             ConsensusMsgType
		good, malformed interface{}
	}{
		{"proposal", MsgProposal,
			&Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qc(view - 1)},
			&Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qc(view)}},
		{"vote", MsgVote,
			&Vote{View: view, Voter: 1, Signature: sig},
			&Vote{View: view, Voter: 1, Signature: sig, HighTC: tc(MaxCertView)}},
		{"commit vote", MsgCommitVote,
			&CommitVote{View: view, Voter: 1, Signature: sig},
			&CommitVote{View: view, Voter: 1, Signature: sig, HighTC: tc(MaxCertView)}},
		{"prepare qc", MsgPrepareQC,
			&PrepareQCMsg{View: view, QC: qc(view)},
			&PrepareQCMsg{View: view, QC: qc(MaxCertView)}},
		{"new view", MsgNewView,
			&NewViewMsg{View: view, Leader: 1, Signature: sig, TimeoutCert: *tc(view - 1)},
			&NewViewMsg{View: view, Leader: 1, Signature: sig, TimeoutCert: *tc(MaxCertView)}},
		{"decide", MsgDecide,
			&Decide{View: view, CommitQC: qc(view)},
			&Decide{View: view, CommitQC: qc(view - 1)}},
	}
	t0 := time.Unix(1_800_000_000, 0)
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			good := v13Envelope(t, v, &ConsensusMsg{Type: k.typ, Payload: k.good})
			bad := v13Envelope(t, v, &ConsensusMsg{Type: k.typ, Payload: k.malformed})
			s, e, out := v13Service(t, v)
			committee, verify := countConsensusMsgHooks(t)
			// Every verify slot taken: a non-Timeout must not need one.
			for i := 0; i < consensusMsgVerifyInFlight; i++ {
				s.consensusMsgVerifySlots <- struct{}{}
			}
			before := e.CurrentView()
			if got := s.handleConsensusMsgAt(good, "A", t0); got != consensusMsgTaken {
				t.Fatalf("well-formed: answer %d, want 0", got)
			}
			if got := s.handleConsensusMsgAt(good, "A", t0.Add(time.Millisecond)); got != consensusMsgRateLimited {
				t.Fatalf("over the rate limit: answer %d, want 2", got)
			}
			if got := s.handleConsensusMsgAt(bad, "B", t0); got != consensusMsgInvalid {
				t.Fatalf("malformed: answer %d, want 1", got)
			}
			if got := s.handleConsensusMsgAt(bad, "B", t0.Add(time.Millisecond)); got != consensusMsgRateLimited {
				t.Fatalf("malformed over the rate limit: answer %d, want 2", got)
			}
			if committee.Load() != 0 || verify.Load() != 0 {
				t.Fatalf("committee %d verify %d", committee.Load(), verify.Load())
			}
			if len(s.consensusMsgVerifySlots) != consensusMsgVerifyInFlight || !s.passed.empty() || e.CurrentView() != before {
				t.Fatal("a non-Timeout touched a verify slot, the seen set or the engine")
			}
			noOutput(t, out)
		})
	}

	// A well-formed Vote with voter 0xFFFFFFFF: 0, its index not judged;
	// truncated: 1.
	t.Run("vote voter 0xFFFFFFFF", func(t *testing.T) {
		vote := v13Envelope(t, v, &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: view, Voter: 0xFFFFFFFF, Signature: sig}})
		s, _, out := v13Service(t, v)
		committee, verify := countConsensusMsgHooks(t)
		if got := s.handleConsensusMsgAt(vote, "A", t0); got != consensusMsgTaken {
			t.Fatalf("answer %d, want 0", got)
		}
		if got := s.handleConsensusMsgAt(truncated(vote), "B", t0); got != consensusMsgInvalid {
			t.Fatalf("truncated: answer %d, want 1", got)
		}
		if committee.Load() != 0 || verify.Load() != 0 {
			t.Fatalf("committee %d verify %d", committee.Load(), verify.Load())
		}
		noOutput(t, out)
	})

	// Kind-independent decode failures: 1.
	valid := unhex(t, v.Messages["timeout"].Envelope)
	unknownKind := append([]byte(nil), valid...)
	unknownKind[h2V4HeaderSize] = 9
	trailing := append(append([]byte(nil), valid...), 0)
	trailingLen := append([]byte(nil), trailing...)
	binary.LittleEndian.PutUint32(trailingLen[79:83], uint32(len(trailingLen)-h2V4HeaderSize))
	for name, req := range map[string][]byte{"unknown kind byte": unknownKind, "trailing byte": trailing, "trailing byte, length adjusted": trailingLen} {
		s, _, _ := v13Service(t, v)
		if got := s.handleConsensusMsgAt(req, "A", t0); got != consensusMsgInvalid {
			t.Fatalf("%s: answer %d, want 1", name, got)
		}
	}
}

// Bitmap width is committee-dependent: a Timeout's HighQC of the wrong
// width is 1 with the committee known and 2 without it (no slot, no BLS); a
// NewView whose TC has the wrong width is dropped with 0.
func TestConsensusMsgBitmapWidthAfterCommittee(t *testing.T) {
	v := loadV13(t)
	view := ViewNumber(v.Messages["timeout"].View)
	sig := make([]byte, 96)
	sig[0] = 0xc0
	to := v13Timeout(t, v)
	to.HighQC = QuorumCertificate{View: view - 1, AggregateSignature: sig, Signers: make([]bool, 3)}
	env := v13Envelope(t, v, &ConsensusMsg{Type: MsgTimeout, Payload: to})
	t0 := time.Unix(1_800_000_000, 0)

	for _, known := range []bool{true, false} {
		s, _, out := v13Service(t, v)
		committee, verify := countConsensusMsgHooks(t)
		consensusMsgCommitteeKnown = func(*ConsensusEngine, ViewNumber) bool {
			committee.Add(1)
			return known
		}
		want := consensusMsgInvalid
		if !known {
			want = consensusMsgRateLimited
		}
		if got := s.handleConsensusMsgAt(env, "A", t0); got != want {
			t.Fatalf("timeout HighQC width 3, committee known %v: answer %d, want %d", known, got, want)
		}
		if committee.Load() != 1 || verify.Load() != 0 || len(s.consensusMsgVerifySlots) != 0 || !s.passed.empty() {
			t.Fatalf("committee known %v: committee %d verify %d slots %d", known, committee.Load(), verify.Load(), len(s.consensusMsgVerifySlots))
		}
		noOutput(t, out)
		restoreConsensusMsgHooks()
	}

	nv := v13Envelope(t, v, &ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: view, Leader: 1, Signature: sig,
		TimeoutCert: TimeoutCertificate{View: view - 1, AggregateSignature: sig, Signers: make([]bool, 3),
			HighQC: QuorumCertificate{View: view - 2, AggregateSignature: sig, Signers: make([]bool, 4)}}}})
	s, _, out := v13Service(t, v)
	committee, verify := countConsensusMsgHooks(t)
	if got := s.handleConsensusMsgAt(nv, "A", t0); got != consensusMsgTaken {
		t.Fatalf("new view TC width 3: answer %d, want 0", got)
	}
	if committee.Load() != 0 || verify.Load() != 0 {
		t.Fatalf("new view: committee %d verify %d", committee.Load(), verify.Load())
	}
	noOutput(t, out)
}

// The verifiers bound every bitmap before indexing the set, so a width the
// receiver no longer checks up front cannot reach a pairing or an
// out-of-range key lookup (quorum.go checkQCAggregate / checkTCAggregate).
func TestConsensusMsgVerifierBoundsBitmapWidth(t *testing.T) {
	setup := newTestSetup(t, 4)
	sig := make([]byte, 96)
	for _, width := range []int{0, 3, 5, 1 << 12} {
		signers := make([]bool, width)
		for i := range signers {
			signers[i] = true
		}
		if pairing, err := checkQCAggregate(&QuorumCertificate{View: 7, AggregateSignature: sig, Signers: signers}, setup.vs, []byte("m"), "test"); err == nil || pairing {
			t.Fatalf("QC width %d: err %v pairing %v", width, err, pairing)
		}
		if pairing, err := checkTCAggregate(&TimeoutCertificate{View: 7, AggregateSignature: sig, Signers: signers}, setup.vs, []byte("m")); err == nil || pairing {
			t.Fatalf("TC width %d: err %v pairing %v", width, err, pairing)
		}
	}
}

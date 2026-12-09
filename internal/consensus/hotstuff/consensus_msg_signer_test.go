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
		if committee.Load() != 1 || verify.Load() != 0 || limiterTotal(s) != 1 || !s.consensusMsgSeen.empty() {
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
			if committee.Load() != 0 || verify.Load() != 0 {
				t.Fatalf("%s, committee known %v: committee %d verify %d", name, known, committee.Load(), verify.Load())
			}
			restoreConsensusMsgHooks()
		}
	}
}

// Profile 1 (the committee is always known): every answer equals main's
// (c5b165d6), recorded by running this list there.
func TestConsensusMsgProfile1AnswersUnchanged(t *testing.T) {
	v := loadV13(t)
	view := ViewNumber(v.Messages["timeout"].View)
	sig := make([]byte, 96)
	sig[0] = 0xc0
	qc := func(view ViewNumber) QuorumCertificate {
		return QuorumCertificate{View: view, AggregateSignature: sig, Signers: make([]bool, 4)}
	}
	timeoutWith := func(f func(*TimeoutMessage)) []byte {
		to := v13Timeout(t, v)
		f(to)
		return v13Envelope(t, v, &ConsensusMsg{Type: MsgTimeout, Payload: to})
	}
	msg := func(typ ConsensusMsgType, p interface{}) []byte {
		return v13Envelope(t, v, &ConsensusMsg{Type: typ, Payload: p})
	}
	valid := unhex(t, v.Messages["timeout"].Envelope)
	type step struct {
		name     string
		env      []byte
		notReady bool
		slots    int // verify checks already in flight
		want     byte
	}
	steps := []step{
		{name: "timeout valid", env: valid, want: 0},
		{name: "timeout corrupted signature", env: unhex(t, v.Messages["timeout_corrupted_signature"].Envelope), want: 1},
		{name: "timeout sender 0xFFFFFFFF", env: timeoutWith(func(to *TimeoutMessage) { to.Sender = 0xFFFFFFFF }), want: 1},
		{name: "timeout sender 4 (set size)", env: timeoutWith(func(to *TimeoutMessage) { to.Sender = 4 }), want: 1},
		{name: "timeout sender 0 (wrong key)", env: timeoutWith(func(to *TimeoutMessage) { to.Sender = 0 }), want: 1},
		{name: "timeout view 2^64-1", env: withView(valid, ^uint64(0)), want: 1},
		{name: "timeout truncated", env: truncated(valid), want: 1},
		{name: "timeout HighTC 2^64-1", env: timeoutWith(func(to *TimeoutMessage) {
			to.HighTC = &TimeoutCertificate{View: MaxCertView, AggregateSignature: sig, Signers: make([]bool, 4)}
		}), want: 1},
		{name: "timeout sender 0xFFFFFFFF, not ready", env: timeoutWith(func(to *TimeoutMessage) { to.Sender = 0xFFFFFFFF }), notReady: true, want: 1},
		{name: "timeout valid, not ready", env: valid, notReady: true, want: 2},
		{name: "timeout sender 0xFFFFFFFF, no verify slot", env: timeoutWith(func(to *TimeoutMessage) { to.Sender = 0xFFFFFFFF }), slots: consensusMsgVerifyInFlight, want: 1},
		{name: "timeout valid, no verify slot", env: valid, slots: consensusMsgVerifyInFlight, want: 2},
		{name: "vote voter 1", env: msg(MsgVote, &Vote{View: view, Voter: 1, Signature: sig}), want: 0},
		{name: "vote voter 0xFFFFFFFF", env: msg(MsgVote, &Vote{View: view, Voter: 0xFFFFFFFF, Signature: sig}), want: 1},
		{name: "vote voter 0xFFFFFFFF, not ready", env: msg(MsgVote, &Vote{View: view, Voter: 0xFFFFFFFF, Signature: sig}), notReady: true, want: 1},
		{name: "commit vote voter 4", env: msg(MsgCommitVote, &CommitVote{View: view, Voter: 4, Signature: sig}), want: 1},
		{name: "proposal proposer 0xFFFFFFFF", env: msg(MsgProposal, &Proposal{View: view, Proposer: 0xFFFFFFFF, Signature: sig, JustifyQC: qc(view - 1)}), want: 1},
		{name: "proposal proposer 1", env: msg(MsgProposal, &Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qc(view - 1)}), want: 0},
		{name: "proposal justify = view", env: msg(MsgProposal, &Proposal{View: view, Proposer: 1, Signature: sig, JustifyQC: qc(view)}), want: 0}, // main: no view-bound check for a non-Timeout here
		{name: "new view leader 0xFFFFFFFF", env: msg(MsgNewView, &NewViewMsg{View: view, Leader: 0xFFFFFFFF, Signature: sig, TimeoutCert: TimeoutCertificate{View: view - 1, AggregateSignature: sig, Signers: make([]bool, 4), HighQC: qc(view - 2)}}), want: 1},
		{name: "decide qc view != view", env: msg(MsgDecide, &Decide{View: view, CommitQC: qc(view - 1)}), want: 0}, // main: as above
		{name: "decide", env: msg(MsgDecide, &Decide{View: view, CommitQC: qc(view)}), want: 0},
		{name: "prepare qc width 3", env: msg(MsgPrepareQC, &PrepareQCMsg{View: view, QC: QuorumCertificate{View: view, AggregateSignature: sig, Signers: make([]bool, 3)}}), want: 1},
	}
	t0 := time.Unix(1_800_000_000, 0)
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			s, e, _ := v13Service(t, v)
			if e.p1SetHint.Load() == nil {
				t.Fatal("not a profile-1 receiver")
			}
			for i := 0; i < st.slots; i++ {
				s.consensusMsgVerifySlots <- struct{}{}
			}
			if st.notReady {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				s.ctx = ctx
			}
			if got := s.handleConsensusMsgAt(st.env, peer.ID("A"), t0); got != st.want {
				t.Fatalf("answer %d, main answered %d", got, st.want)
			}
		})
	}
}

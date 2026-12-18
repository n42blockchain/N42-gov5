// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// guardOnP2P reports the prototype guard on and exposes no pubsub router.
type guardOnP2P struct{}

func (guardOnP2P) ConsensusGossipGuardEnabled() bool { return true }

// Section 5 unit cases for the prototype guard, through the real topic
// validator: a valid message of every type is Accepted once; a forged
// signature is Ignored and not delivered; a valid signature rewrapped with
// an invalid certificate is Ignored, delivered locally and does not take
// the key, so the honest copy is still Accepted; a far-future message is
// delivered locally only; an own message bypasses the guard.
func TestGossipGuardVerdicts(t *testing.T) {
	setup := newTestSetup(t, floodN)
	e, _ := newTestEngine(t, setup, 0)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	k := &floodKeys{setup: setup, ref: e}
	s := vtfService(t, e)
	s.p2p = struct {
		guardOnP2P
		vtfSelfP2P
	}{vtfSelfP2P: vtfSelfP2P{id: "self"}}
	s.guard = newGossipGuard()
	late := make(chan lateGossip, 64)
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, late)
	ctx := context.Background()
	const v = ViewNumber(50)
	e.viewHint.Store(uint64(v))
	certs := map[ViewNumber]QuorumCertificate{v - 2: k.voteQC(v - 2), v - 1: k.voteQC(v - 1), v: k.voteQC(v)}
	msgs := k.honestView(t, v, certs)
	from := peer.ID("relay")
	pm := func(m *ConsensusMsg) *pubsub.Message {
		x := vtfPubsubMsg(vtfGossip(t, m), false)
		x.ReceivedFrom = from
		return x
	}
	drainLate := func() int {
		n := 0
		for {
			select {
			case <-late:
				n++
			default:
				return n
			}
		}
	}

	// Rewrapped first: valid signature, invalid HighTC.
	vote := msgs[1].msg.Payload.(*Vote)
	bad := *vote
	bad.HighTC = &TimeoutCertificate{View: v - 1, AggregateSignature: k.sign(floodByz, []byte("x")), Signers: floodQuorumBitmap()}
	if r := val(ctx, from, pm(&ConsensusMsg{Type: MsgVote, Payload: &bad})); r != pubsub.ValidationIgnore {
		t.Fatalf("rewrapped vote: %v, want ignore", r)
	}
	if n := drainLate(); n != 1 {
		t.Fatalf("rewrapped vote handed to the engine %d times, want 1", n)
	}
	// Every honest message is Accepted once, the second copy Ignored.
	for _, m := range msgs {
		if r := val(ctx, from, pm(m.msg)); r != pubsub.ValidationAccept {
			t.Fatalf("%v from %d: %v, want accept", m.msg.Type, m.origin, r)
		}
		if r := val(ctx, from, pm(m.msg)); r != pubsub.ValidationIgnore {
			t.Fatalf("second %v: %v, want ignore", m.msg.Type, r)
		}
	}
	// Forged signature: a fresh key slot (view v+1), wrong signature.
	forged := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v + 1, BlockHash: floodBlock(v + 1), Voter: 2,
		Signature: k.sign(3, e.voteSigningMessage(v+1, floodBlock(v+1)))}}
	if r := val(ctx, from, pm(forged)); r != pubsub.ValidationIgnore {
		t.Fatalf("forged: %v, want ignore", r)
	}
	if n := drainLate(); n != 0 {
		t.Fatalf("forged vote handed to the engine %d times", n)
	}
	// The real one for that slot still passes.
	good := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v + 1, BlockHash: floodBlock(v + 1), Voter: 2,
		Signature: k.sign(2, e.voteSigningMessage(v+1, floodBlock(v+1)))}}
	if r := val(ctx, from, pm(good)); r != pubsub.ValidationAccept {
		t.Fatalf("good after forged: %v, want accept", r)
	}
	// Far future: delivered locally, not forwarded.
	far := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v + 10, BlockHash: floodBlock(v + 10), Voter: 2,
		Signature: k.sign(2, e.voteSigningMessage(v+10, floodBlock(v+10)))}}
	if r := val(ctx, from, pm(far)); r != pubsub.ValidationIgnore {
		t.Fatalf("far future: %v, want ignore", r)
	}
	if n := drainLate(); n != 1 {
		t.Fatalf("far future handed to the engine %d times, want 1", n)
	}
	// Own message: not judged by the guard, even a duplicate key.
	own := pm(msgs[1].msg)
	own.ReceivedFrom = "self"
	if r := val(ctx, "self", own); r != pubsub.ValidationAccept {
		t.Fatalf("own: %v, want accept", r)
	}
	st := s.guard.stats()
	if st.BadSig != 1 || st.BadCert != 1 || st.FarFuture != 1 || st.Forward != uint64(len(msgs))+1 {
		t.Fatalf("stats %+v", st)
	}
}

// With the guard off (no ConsensusGossipGuardEnabled), the validator has no
// guard and a forged signature is Accepted as on main.
func TestGossipGuardOffIsMain(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetProfile1(setup.vs)
	s := vtfService(t, e)
	if gossipGuardOn(s.p2p) {
		t.Fatal("guard on without the switch")
	}
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, nil)
	forged := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: e.CurrentView(), Voter: 1, Signature: make([]byte, 96)}}
	if r := val(context.Background(), "p", vtfPubsubMsg(vtfGossip(t, forged), false)); r != pubsub.ValidationAccept {
		t.Fatalf("guard off: %v, want accept (main behaviour)", r)
	}
}

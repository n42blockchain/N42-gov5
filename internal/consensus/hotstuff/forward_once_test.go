// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// foQC is a genuine QC over msg signed by signers.
func foQC(t *testing.T, setup *testSetup, view ViewNumber, hash types.Hash, msg []byte, signers ...int) QuorumCertificate {
	t.Helper()
	vc := NewVoteCollector(view, hash, setup.vs.Len())
	for _, i := range signers {
		if err := vc.AddVote(ValidatorIndex(i), setup.keys[i].Sign(msg)); err != nil {
			t.Fatal(err)
		}
	}
	qc, err := vc.BuildQCWithMessage(setup.vs, msg)
	if err != nil {
		t.Fatal(err)
	}
	return *qc
}

// foTC is a genuine TC of view signed by signers, carrying the genesis QC.
func foTC(t *testing.T, setup *testSetup, e *ConsensusEngine, view ViewNumber, signers ...int) *TimeoutCertificate {
	t.Helper()
	c := NewTimeoutCollector(view, setup.vs.Len())
	for _, i := range signers {
		if err := c.AddTimeout(ValidatorIndex(i), setup.keys[i].Sign(e.timeoutSigningMessage(view)), GenesisQC()); err != nil {
			t.Fatal(err)
		}
	}
	tc, err := c.BuildTCWithMessages(setup.vs, e.timeoutSigningMessage(view), func(*QuorumCertificate) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return tc
}

// foService is a profile-1 (H2-v4) service at view 20 with its consensus
// topic validator and late channel.
func foService(t *testing.T) (*testSetup, *ConsensusEngine, *Service, pubsub.ValidatorEx, chan lateGossip) {
	t.Helper()
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	e.mu.Lock()
	if err := e.advanceToView(20); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()
	s := vtfService(t, e)
	late := make(chan lateGossip, 16)
	return setup, e, s, s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, late), late
}

func foExpect(t *testing.T, val pubsub.ValidatorEx, late chan lateGossip, what string, msg *ConsensusMsg, want pubsub.ValidationResult, delivered bool) {
	t.Helper()
	if r := val(context.Background(), "relay", vtfPubsubMsg(vtfGossip(t, msg), false)); r != want {
		t.Fatalf("%s: %v, want %v", what, r, want)
	}
	select {
	case <-late:
		if !delivered {
			t.Fatalf("%s: handed to the engine", what)
		}
	case <-time.After(20 * time.Millisecond):
		if delivered {
			t.Fatalf("%s: not handed to the engine", what)
		}
	}
}

// A signed Timeout re-wrapped with another genuine HighQC gets a new id and
// still verifies: it is not forwarded, and is handed to the engine only
// when its HighQC is higher. A forged HighQC fails verification.
func TestForwardOnceTimeoutRewrapped(t *testing.T) {
	setup, e, s, val, late := foService(t)
	const v = ViewNumber(20)
	sig := setup.keys[1].Sign(e.timeoutSigningMessage(v)).Marshal()
	timeout := func(hq QuorumCertificate) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: hq, Sender: 1, Signature: sig}}
	}
	h17, h18 := types.Hash{0x17}, types.Hash{0x18}
	qcA := foQC(t, setup, 17, h17, e.voteSigningMessage(17, h17), 0, 1, 2)
	qcB := foQC(t, setup, 17, h17, e.voteSigningMessage(17, h17), 1, 2, 3)
	qcHigh := foQC(t, setup, 18, h18, e.voteSigningMessage(18, h18), 0, 2, 3)
	// The subscription hands the first copy to the engine (Accept).
	foExpect(t, val, late, "first copy", timeout(qcA), pubsub.ValidationAccept, false)
	foExpect(t, val, late, "same HighQC, other bitmap", timeout(qcB), pubsub.ValidationIgnore, false)
	foExpect(t, val, late, "higher HighQC", timeout(qcHigh), pubsub.ValidationIgnore, true)
	foExpect(t, val, late, "higher HighQC again", timeout(qcHigh), pubsub.ValidationIgnore, false)
	bad := qcHigh
	bad.View = 19
	failures := s.gossipVerify.failures.Load()
	foExpect(t, val, late, "forged HighQC", timeout(bad), pubsub.ValidationIgnore, false)
	if s.gossipVerify.failures.Load() != failures+1 {
		t.Fatal("forged HighQC not counted as a failed verification")
	}
	// Own publishes are always forwarded.
	if r := val(context.Background(), "", vtfPubsubMsg(vtfGossip(t, timeout(qcB)), true)); r != pubsub.ValidationAccept {
		t.Fatalf("own re-send: %v, want accept", r)
	}
	if n := s.gossipForward.size(); n != 1 {
		t.Fatalf("%d keys, want 1", n)
	}
}

// A Vote's HighTC is SyncInfo: a copy with a bad one still verifies and is
// forwarded first; the copy with a genuine one is forwarded once after it
// (a racing bad attachment cannot hold the honest copy back); any further
// copy is not forwarded, and is handed to the engine only with a higher
// genuine TC.
func TestForwardOnceVoteHighTC(t *testing.T) {
	setup, e, _, val, late := foService(t)
	const v = ViewNumber(20)
	hash := types.Hash{0x20}
	vote := func(tc *TimeoutCertificate) *ConsensusMsg {
		m := vtfVote(setup, e, v, 2, hash)
		m.Payload.(*Vote).HighTC = tc
		return m
	}
	badTC := foTC(t, setup, e, 18, 0, 1, 2)
	badTC.View = 19 // signatures over view 18: does not verify for 19
	tcA := foTC(t, setup, e, 19, 0, 1, 2)
	tcB := foTC(t, setup, e, 19, 1, 2, 3)
	tcHigh := foTC(t, setup, e, 20, 0, 1, 3)
	foExpect(t, val, late, "bad HighTC first", vote(badTC), pubsub.ValidationAccept, false)
	foExpect(t, val, late, "genuine HighTC", vote(tcA), pubsub.ValidationAccept, false)
	foExpect(t, val, late, "same TC view, other bitmap", vote(tcB), pubsub.ValidationIgnore, false)
	foExpect(t, val, late, "no HighTC", vote(nil), pubsub.ValidationIgnore, false)
	foExpect(t, val, late, "higher genuine TC", vote(tcHigh), pubsub.ValidationIgnore, true)
	bad2 := *tcHigh
	bad2.View = 21
	foExpect(t, val, late, "higher bad TC", vote(&bad2), pubsub.ValidationIgnore, false)
}

// A Proposal's TxRootHash is not signed: a copy that disagrees with the
// forwarded one is forwarded once (the engine cancels the expectation of a
// block whose copies disagree); a third copy is not. Another genuine
// JustifyQC (other bitmap) is not forwarded.
func TestForwardOnceProposal(t *testing.T) {
	setup, e, _, val, late := foService(t)
	const v = ViewNumber(20)
	h19 := types.Hash{0x19}
	block := types.Hash{0x21}
	sig := setup.keys[0].Sign(e.proposalSigningMessage(v, block)).Marshal()
	prop := func(j QuorumCertificate, txRoot byte) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: v, BlockHash: block, JustifyQC: j,
			Proposer: 0, Signature: sig, TxRootHash: types.Hash{txRoot}}}
	}
	qcA := foQC(t, setup, 19, h19, e.voteSigningMessage(19, h19), 0, 1, 2)
	qcB := foQC(t, setup, 19, h19, e.voteSigningMessage(19, h19), 1, 2, 3)
	foExpect(t, val, late, "first copy", prop(qcA, 1), pubsub.ValidationAccept, false)
	foExpect(t, val, late, "other JustifyQC bitmap", prop(qcB, 1), pubsub.ValidationIgnore, false)
	foExpect(t, val, late, "other TxRootHash", prop(qcA, 2), pubsub.ValidationAccept, false)
	foExpect(t, val, late, "third TxRootHash", prop(qcA, 3), pubsub.ValidationIgnore, false)
}

// The table stays bounded per signer and never prunes against this node's
// view: a signer flooding views (whoever relays it) drops only its own
// keys, and another signer's key survives.
func TestForwardOncePerSignerTable(t *testing.T) {
	f := newForwardOnce()
	vote := func(view ViewNumber, voter ValidatorIndex) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: view, Voter: voter}}
	}
	if fwd, _ := f.admit(vote(7, 1), false, true); !fwd {
		t.Fatal("first vote not forwarded")
	}
	for i := 0; i < 3*forwardOncePerSigner; i++ {
		f.admit(vote(ViewNumber(1_000_000+i), 3), false, true)
	}
	if n := f.size(); n > forwardOncePerSigner+1 {
		t.Fatalf("%d keys, want at most %d", n, forwardOncePerSigner+1)
	}
	if fwd, _ := f.admit(vote(7, 1), false, true); fwd {
		t.Fatal("signer 3's flood pruned signer 1's key: the copy was forwarded again")
	}
	// Certificate kinds have their own table.
	d := &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: 7}}
	if fwd, _ := f.admit(d, false, true); !fwd {
		t.Fatal("first Decide not forwarded")
	}
	if fwd, _ := f.admit(d, false, true); fwd {
		t.Fatal("second Decide of the view forwarded")
	}
}

// A node far behind the network (or just restarted) accepts and forwards
// honest messages for the network's views, and still forwards one per
// signed content: nothing is keyed on its own view.
func TestGossipVerifyLaggingNode(t *testing.T) {
	setup, e, s, _ := gvService(t, "member")
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, make(chan lateGossip, 4))
	ctx := context.Background()
	if v := e.CurrentView(); v > 1 {
		t.Fatalf("engine starts at view %d", v)
	}
	const from, to = ViewNumber(500), ViewNumber(1500)
	for v := from; v < to; v++ {
		msg := vtfVote(setup, e, v, ValidatorIndex(v%4), types.Hash{0x70, byte(v), byte(v >> 8)})
		if r := val(ctx, "member", vtfPubsubMsg(vtfGossip(t, msg), false)); r != pubsub.ValidationAccept {
			t.Fatalf("honest vote for view %d at a node on view %d: %v, want accept", v, e.CurrentView(), r)
		}
	}
	// The first key is still held: a re-wrapped copy (a genuine HighTC
	// added) is not forwarded.
	re := vtfVote(setup, e, from, ValidatorIndex(from%4), types.Hash{0x70, byte(from & 0xff), byte(from >> 8)})
	re.Payload.(*Vote).HighTC = foTC(t, setup, e, 3, 0, 1, 2)
	if r := val(ctx, "stranger", vtfPubsubMsg(vtfGossip(t, re), false)); r != pubsub.ValidationIgnore {
		t.Fatalf("re-wrapped vote at a lagging node: %v, want ignore", r)
	}
}

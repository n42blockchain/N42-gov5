// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
)

type mgDecideP2P struct {
	noopFollowerP2P
	cut chan peer.ID
}

func (p mgDecideP2P) Disconnect(pid peer.ID) error { p.cut <- pid; return nil }

// The Decide topic (DecideFollower) is gated like the member's entry
// points: a non-member's or an over-budget peer's Decide is Ignored before
// decode (garbage would otherwise be Rejected), a member's valid Decide is
// still accepted and committed, a flooding non-member is disconnected, and
// with no member list nothing changes.
func TestDecideTopicMemberGate(t *testing.T) {
	setup := newTestSetup(t, 4)
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	ctx := context.Background()
	garbage := vtfPubsubMsg([]byte{0x01, 0x02}, false)

	// Gate off: unchanged.
	chain0 := &followerChain{missing: map[types.Hash]bool{}}
	f0, err := NewDecideFollower(newFollowerTestEngine(t, setup), chain0, noopFollowerP2P{}, identity)
	if err != nil {
		t.Fatal(err)
	}
	f0.SetMemberGate(MemberGateConfig{}, "self")
	if f0.gate.enabled() || mxGateEnabled.Get() != 0 {
		t.Fatal("gate on with no member list")
	}
	if r := f0.decideTopicValidator()(ctx, "anyone", garbage); r != pubsub.ValidationReject {
		t.Fatalf("gate off, garbage: %v, want reject (decoded)", r)
	}

	chain := &followerChain{missing: map[types.Hash]bool{}}
	p2p := mgDecideP2P{cut: make(chan peer.ID, 4)}
	f, err := NewDecideFollower(newFollowerTestEngine(t, setup), chain, p2p, identity)
	if err != nil {
		t.Fatal(err)
	}
	f.SetMemberGate(MemberGateConfig{Members: []peer.ID{"member"}, PeerRate: 10, PeerBurst: 20}, "self")
	if mxGateEnabled.Get() != 1 || mxGateMembers.Get() != 1 {
		t.Fatal("gate gauges not set")
	}
	val := f.decideTopicValidator()
	b1 := repeatedHash(0x01)
	good := followerDecideGossip(t, setup, identity, 2, b1, []int{0, 1, 2})

	// A non-member's Decide, valid or not, is Ignored before decode.
	if r := val(ctx, "stranger", vtfPubsubMsg(good, false)); r != pubsub.ValidationIgnore {
		t.Fatalf("non-member valid Decide: %v, want ignore", r)
	}
	if r := val(ctx, "stranger", garbage); r != pubsub.ValidationIgnore {
		t.Fatalf("non-member garbage: %v, want ignore (before decode)", r)
	}
	// A member's valid Decide is accepted and committed.
	m := vtfPubsubMsg(good, false)
	if r := val(ctx, "member", m); r != pubsub.ValidationAccept {
		t.Fatalf("member's Decide: %v, want accept", r)
	}
	if err := f.handleEnvelope(m.ValidatorData.(*H2V4Envelope)); err != nil {
		t.Fatal(err)
	}
	if len(chain.committed) != 1 || chain.committed[0] != b1 {
		t.Fatalf("commits %v, want b1", chain.committed)
	}
	// Over its budget (depth 20) a member's input is Ignored before decode.
	for i := 0; i < 19; i++ {
		val(ctx, "member", garbage)
	}
	if r := val(ctx, "member", garbage); r != pubsub.ValidationIgnore {
		t.Fatalf("member over budget: %v, want ignore", r)
	}
	// A non-member flooding for over a second is disconnected.
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		val(ctx, "flooder", garbage)
	}
	select {
	case pid := <-p2p.cut:
		if pid != "flooder" {
			t.Fatalf("disconnected %s, want flooder", pid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("flooding non-member not disconnected")
	}
}

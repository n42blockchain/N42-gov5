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

// The Decide topic is verified before it is forwarded, whoever relayed it:
// a non-member's valid Decide is accepted and committed; a Decide whose
// CommitQC does not verify is ignored and counted against the relay; a
// member is never cut off for that, a non-member past its failure budget
// is disconnected (what it delivered is still judged), and a re-wrapped
// Decide is not forwarded. With no member list nobody is cut off.
func TestDecideTopicVerifyBeforeForward(t *testing.T) {
	setup := newTestSetup(t, 4)
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	ctx := context.Background()
	b1 := repeatedHash(0x01)
	good := followerDecideGossip(t, setup, identity, 2, b1, []int{0, 1, 2})
	short := followerDecideGossip(t, setup, identity, 3, repeatedHash(0x02), []int{0, 1}) // below quorum

	// No member list: verified, nobody cut off.
	chain0 := &followerChain{missing: map[types.Hash]bool{}}
	p2p0 := mgDecideP2P{cut: make(chan peer.ID, 4)}
	f0, err := NewDecideFollower(newFollowerTestEngine(t, setup), chain0, p2p0, identity)
	if err != nil {
		t.Fatal(err)
	}
	f0.SetMemberGate(MemberGateConfig{}, "self")
	if f0.gate.enabled() || mxGateEnabled.Get() != 0 {
		t.Fatal("gate on with no member list")
	}
	val0 := f0.decideTopicValidator()
	for i := 0; i < 100; i++ {
		if r := val0(ctx, "anyone", vtfPubsubMsg(short, false)); r != pubsub.ValidationIgnore {
			t.Fatalf("no list, unverifiable Decide: %v, want ignore", r)
		}
	}
	if r := val0(ctx, "anyone", vtfPubsubMsg(good, false)); r != pubsub.ValidationAccept {
		t.Fatalf("no list, valid Decide: %v, want accept", r)
	}
	select {
	case pid := <-p2p0.cut:
		t.Fatalf("no list: %s disconnected", pid)
	case <-time.After(50 * time.Millisecond):
	}

	chain := &followerChain{missing: map[types.Hash]bool{}}
	p2p := mgDecideP2P{cut: make(chan peer.ID, 4)}
	f, err := NewDecideFollower(newFollowerTestEngine(t, setup), chain, p2p, identity)
	if err != nil {
		t.Fatal(err)
	}
	f.SetMemberGate(MemberGateConfig{Members: []peer.ID{"member"}}, "self")
	if mxGateEnabled.Get() != 1 || mxGateMembers.Get() != 1 {
		t.Fatal("gate gauges not set")
	}
	val := f.decideTopicValidator()

	// A non-member relaying a valid Decide: accepted and committed.
	m := vtfPubsubMsg(good, false)
	if r := val(ctx, "stranger", m); r != pubsub.ValidationAccept {
		t.Fatalf("valid Decide via a non-member: %v, want accept", r)
	}
	f.commitDecide(m.ValidatorData.(*verifiedDecide).decide)
	if len(chain.committed) != 1 || chain.committed[0] != b1 {
		t.Fatalf("commits %v, want b1", chain.committed)
	}
	// A member relaying unverifiable Decides is only counted.
	for i := 0; i < 100; i++ {
		if r := val(ctx, "member", vtfPubsubMsg(short, false)); r != pubsub.ValidationIgnore {
			t.Fatalf("member, unverifiable Decide: %v, want ignore", r)
		}
	}
	// A non-member is cut off at the failure past its budget.
	garbage := vtfPubsubMsg([]byte{0x01, 0x02}, false)
	for i := 0; i < int(gossipFailBurst); i++ {
		val(ctx, "flooder", vtfPubsubMsg(short, false))
	}
	if r := val(ctx, "flooder", garbage); r != pubsub.ValidationReject {
		t.Fatalf("garbage: %v, want reject", r)
	}
	select {
	case pid := <-p2p.cut:
		if pid != "flooder" {
			t.Fatalf("disconnected %s, want flooder", pid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("non-member past its failure budget not disconnected")
	}
	// Cut off below pubsub (the deny); what it delivered before is still
	// judged on its content.
	good4 := followerDecideGossip(t, setup, identity, 4, repeatedHash(0x04), []int{0, 1, 2})
	if r := val(ctx, "flooder", vtfPubsubMsg(good4, false)); r != pubsub.ValidationAccept {
		t.Fatalf("cut-off peer's valid Decide: %v, want accept", r)
	}
	// The same Decide with another genuine CommitQC bitmap: a new id that
	// verifies, not forwarded (forward_once.go).
	rewrapped := followerDecideGossip(t, setup, identity, 2, b1, []int{1, 2, 3})
	if r := val(ctx, "stranger", vtfPubsubMsg(rewrapped, false)); r != pubsub.ValidationIgnore {
		t.Fatalf("re-wrapped Decide: %v, want ignore", r)
	}
	select {
	case pid := <-p2p.cut:
		t.Fatalf("%s disconnected, want only the flooder", pid)
	case <-time.After(50 * time.Millisecond):
	}
}

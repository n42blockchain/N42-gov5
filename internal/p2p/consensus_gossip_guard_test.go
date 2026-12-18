// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
)

func guardRPC(topics ...string) *pubsub.RPC {
	rpc := &pubsub.RPC{}
	for _, t := range topics {
		t := t
		rpc.Publish = append(rpc.Publish, &pb.Message{Topic: &t, Data: []byte(t)})
	}
	return rpc
}

// The budget applies per peer to consensus topics only, removes only the
// messages over it, and refills with time.
func TestConsensusGossipGuardBudget(t *testing.T) {
	g := NewConsensusGossipGuard(ConsensusGossipGuardConfig{Budget: 3, Window: time.Second})
	now := time.Unix(1000, 0)
	g.now = func() time.Time { return now }
	cons := "/n42/01020304/" + GossipHotStuffConsensusMessage + "/ssz_snappy"
	other := "/n42/01020304/" + GossipTransactionMessage + "/ssz_snappy"
	a, b := peer.ID("a"), peer.ID("b")

	rpc := guardRPC(cons, other, cons, cons, cons, other, H2V4Topic)
	if err := g.Inspect(a, rpc); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range rpc.Publish {
		got = append(got, m.GetTopic())
	}
	want := []string{cons, other, cons, cons, other}
	if len(got) != len(want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("kept %v, want %v", got, want)
		}
	}
	// b has its own budget.
	rpc = guardRPC(cons, cons, cons)
	_ = g.Inspect(b, rpc)
	if len(rpc.Publish) != 3 {
		t.Fatalf("b kept %d, want 3", len(rpc.Publish))
	}
	// a refills one token per third of a second.
	now = now.Add(400 * time.Millisecond)
	rpc = guardRPC(cons, cons)
	_ = g.Inspect(a, rpc)
	if len(rpc.Publish) != 1 {
		t.Fatalf("a after refill kept %d, want 1", len(rpc.Publish))
	}
	st := g.Stats()
	if st.Admitted != 7 || st.Dropped != 3 || st.DroppedByPeer[a] != 3 {
		t.Fatalf("stats %+v", st)
	}
}

// (c): no IDONTWANT below the router's message cap.
func TestConsensusGossipGuardIDontWant(t *testing.T) {
	p := consensusGossipGuardParams(pubsubGossipParam())
	if p.IDontWantMessageThreshold <= int(GossipMaxSize()) {
		t.Fatalf("threshold %d not above the wire cap %d", p.IDontWantMessageThreshold, GossipMaxSize())
	}
	if pubsubGossipParam().IDontWantMessageThreshold != pubsub.GossipSubIDontWantMessageThreshold {
		t.Fatal("default params changed")
	}
}

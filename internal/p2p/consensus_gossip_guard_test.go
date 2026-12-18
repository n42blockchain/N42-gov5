// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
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
	// Known peers start with a full bucket (unknown ones: TestConsensusGossipGuardNewPeerFill).
	g.SetTrustedPeers(func(peer.ID) bool { return true })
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
	if p.IDontWantMessageThreshold != ConsensusGossipIDontWantThreshold || ConsensusGossipIDontWantThreshold != 76490+1 {
		t.Fatalf("threshold %d, want the consensus wire maximum 76490 + 1", p.IDontWantMessageThreshold)
	}
	if p.IDontWantMessageThreshold >= int(GossipMaxSize()) {
		t.Fatalf("threshold %d at or above the wire cap %d: IDONTWANT off for every topic", p.IDontWantMessageThreshold, GossipMaxSize())
	}
	if pubsubGossipParam().IDontWantMessageThreshold != pubsub.GossipSubIDontWantMessageThreshold {
		t.Fatal("default params changed")
	}
}

// Two lanes: a peer over its relay budget still gets the messages it signed
// itself through, on its own-signed lane; a message naming another signer
// stays on the relay lane; an unmapped peer has no own lane.
func TestConsensusGossipGuardOwnLane(t *testing.T) {
	// The decode budget is out of the way here; TestConsensusGossipGuardDecodeBudget.
	g := NewConsensusGossipGuard(ConsensusGossipGuardConfig{Budget: 4, Window: time.Second, OwnBudget: 3, OwnWindow: time.Second, DecodeBudget: 64})
	now := time.Unix(1000, 0)
	g.now = func() time.Time { return now }
	cons := "/n42/01020304/" + GossipHotStuffConsensusMessage + "/ssz_snappy"
	relayer, other, unmapped := peer.ID("relayer"), peer.ID("other"), peer.ID("unmapped")
	// Data is "s<index>": the signer the decoder reads.
	decode := func(topic string, data []byte) (int, bool) {
		if topic != cons || len(data) != 2 || data[0] != 's' {
			return 0, false
		}
		return int(data[1] - '0'), true
	}
	g.SetSignerLane(decode, map[peer.ID]int{relayer: 5, other: 1})
	msgs := func(signers ...byte) *pubsub.RPC {
		rpc := &pubsub.RPC{}
		for _, s := range signers {
			tp, d := cons, []byte{'s', s}
			rpc.Publish = append(rpc.Publish, &pb.Message{Topic: &tp, Data: d})
		}
		return rpc
	}
	signers := func(rpc *pubsub.RPC) string {
		var b []byte
		for _, m := range rpc.Publish {
			b = append(b, m.Data[1])
		}
		return string(b)
	}

	// The relayer exhausts its relay lane with copies signed by others.
	rpc := msgs('0', '1', '2', '3', '4', '6', '0', '1')
	_ = g.Inspect(relayer, rpc)
	if got := signers(rpc); got != "0123" {
		t.Fatalf("relay lane kept %q, want 0123", got)
	}
	// Over its relay budget, its own messages still pass (3 = own burst);
	// a fourth own message overflows to the empty relay lane and is cut,
	// and relayed copies stay cut.
	rpc = msgs('5', '2', '5', '5', '3', '5')
	_ = g.Inspect(relayer, rpc)
	if got := signers(rpc); got != "555" {
		t.Fatalf("over relay budget kept %q, want 555", got)
	}
	st := g.Stats()
	if st.OwnAdmitted != 3 || st.OwnOverflow != 1 || st.OwnDropped != 1 || st.DecodeSkipped != 0 {
		t.Fatalf("own lane stats %+v", st)
	}
	// Own messages do not spend the relay lane: with the own lane full,
	// after a refill the relay lane has exactly its refill.
	now = now.Add(500 * time.Millisecond) // relay +2, own +1.5
	rpc = msgs('5', '0', '1', '2')
	_ = g.Inspect(relayer, rpc)
	if got := signers(rpc); got != "501" {
		t.Fatalf("after refill kept %q, want 501", got)
	}
	// Another mapped peer has its own lanes: 3 own, then the overflow
	// spends its (untouched) relay lane.
	rpc = msgs('1', '1', '1', '1', '1')
	_ = g.Inspect(other, rpc)
	if got := signers(rpc); got != "11111" {
		t.Fatalf("other kept %q, want 11111 (3 own + 2 overflow on its relay lane)", got)
	}
	// An unmapped (unknown) peer only has the relay lane, whatever it
	// carries, and its new bucket starts at a quarter of the burst (NS2).
	rpc = msgs('5', '5', '5', '5', '5')
	_ = g.Inspect(unmapped, rpc)
	if got := signers(rpc); got != "5" {
		t.Fatalf("unmapped kept %q, want 5", got)
	}
	// The lane off: everything is relay traffic again.
	g.SetSignerLane(nil, nil)
	now = now.Add(10 * time.Second)
	rpc = msgs('5', '5', '5', '5', '5', '5')
	_ = g.Inspect(relayer, rpc)
	if got := signers(rpc); got != "5555" {
		t.Fatalf("lane off kept %q, want 5555", got)
	}
}

// With the guard off (the default) the pubsub options, gossip parameters
// and raw tracer are those of a guard-less node; the guard adds exactly one
// option (the RPC inspector), raises only the IDONTWANT threshold and
// attaches the drop counters.
func TestConsensusGossipGuardOffOptions(t *testing.T) {
	for _, noDiscovery := range []bool{false, true} {
		s := &Service{cfg: &conf.P2PConfig{NoDiscovery: noDiscovery}}
		if s.ConsensusGossipGuardEnabled() || s.ConsensusGossipGuard() != nil {
			t.Fatal("guard on by default")
		}
		if s.SetConsensusSignerLane(func(string, []byte) (int, bool) { return 0, true }, map[peer.ID]int{"a": 0}) {
			t.Fatal("signer lane set with the guard off")
		}
		off := len(s.pubsubOptions())
		if !reflect.DeepEqual(s.gossipParams(), pubsubGossipParam()) {
			t.Fatal("guard off: gossip parameters changed")
		}
		if s.gossipTracer().drops != nil {
			t.Fatal("guard off: tracer counts drops")
		}

		s.gossipGuard = NewConsensusGossipGuard(ConsensusGossipGuardConfig{})
		if on := len(s.pubsubOptions()); on != off+1 {
			t.Fatalf("guard on: %d options, want %d + 1", on, off)
		}
		want := pubsubGossipParam()
		want.IDontWantMessageThreshold = ConsensusGossipIDontWantThreshold
		if !reflect.DeepEqual(s.gossipParams(), want) {
			t.Fatal("guard on: gossip parameters differ beyond the IDONTWANT threshold")
		}
		if s.gossipTracer().drops == nil {
			t.Fatal("guard on: tracer does not count drops")
		}
	}
}

// Review S4: idle per-peer state is swept and every map is capped.
func TestConsensusGossipGuardStateBounded(t *testing.T) {
	g := NewConsensusGossipGuard(ConsensusGossipGuardConfig{Budget: 8, Window: time.Second}) // unknown peers start at 2
	now := time.Unix(1000, 0)
	g.now = func() time.Time { return now }
	topic := "/n42/01020304/" + GossipHotStuffConsensusMessage + "/ssz_snappy"
	send := func(p peer.ID, n int) {
		rpc := &pubsub.RPC{}
		for i := 0; i < n; i++ {
			rpc.Publish = append(rpc.Publish, &pb.Message{Topic: &topic, Data: []byte{byte(i)}})
		}
		_ = g.Inspect(p, rpc)
	}
	// More peers than the cap, each over its budget: maps stay capped.
	for i := 0; i < consensusGuardMaxPeers+100; i++ {
		send(peer.ID(fmt.Sprintf("churn-%d", i)), 3)
	}
	g.mu.Lock()
	nb, nd := len(g.buckets), len(g.dropped)
	g.mu.Unlock()
	// The cap counts peers; the one shared overflow entry comes on top.
	if nb > consensusGuardMaxPeers+1 || nd > consensusGuardMaxPeers+1 {
		t.Fatalf("buckets %d, dropped %d: above the cap %d plus the overflow entry", nb, nd, consensusGuardMaxPeers)
	}
	// Peers above the cap share the overflow bucket: its budget is spent.
	rpc := &pubsub.RPC{}
	rpc.Publish = []*pb.Message{{Topic: &topic, Data: []byte{1}}}
	_ = g.Inspect("one-more", rpc)
	if len(rpc.Publish) != 0 {
		t.Fatal("a peer above the cap did not share the spent overflow bucket")
	}
	// After the sweep interval every idle bucket is full again: swept.
	now = now.Add(consensusGuardSweepEvery + time.Second)
	send("fresh", 1)
	g.mu.Lock()
	nb, nd = len(g.buckets), len(g.dropped)
	g.mu.Unlock()
	if nb != 1 || nd != 0 {
		t.Fatalf("after the sweep: %d buckets, %d drop counts, want 1 and 0", nb, nd)
	}
}

// Review S5 and third review NB1: signer decodes are bounded per peer, but
// the budget sits behind the lane split. A decode that finds the peer's own
// message is paid by its own lane, and once the shared budget is spent the
// own-decode allowance (4 x OwnBudget) keeps decoding, so a relayed flood
// above the shared budget does not hide the peer's own messages.
func TestConsensusGossipGuardDecodeBudget(t *testing.T) {
	g := NewConsensusGossipGuard(ConsensusGossipGuardConfig{Budget: 1000, Window: time.Second, OwnBudget: 2, OwnWindow: time.Second, DecodeBudget: 5})
	now := time.Unix(1000, 0)
	g.now = func() time.Time { return now }
	cons := "/n42/01020304/" + GossipHotStuffConsensusMessage + "/ssz_snappy"
	calls := 0
	decode := func(topic string, data []byte) (int, bool) {
		calls++
		return int(data[0]), true
	}
	g.SetSignerLane(decode, map[peer.ID]int{"m": 7})
	rpc := func(signers ...byte) *pubsub.RPC {
		r := &pubsub.RPC{}
		for _, s := range signers {
			tp := cons
			r.Publish = append(r.Publish, &pb.Message{Topic: &tp, Data: []byte{s}})
		}
		return r
	}
	relays := func(n int) []byte { return bytes.Repeat([]byte{1}, n) }
	// Relayed copies only: the shared budget (5), then the own-decode
	// allowance (8); the rest are not decoded.
	_ = g.Inspect("m", rpc(relays(20)...))
	if calls != 13 || g.Stats().DecodeSkipped != 7 {
		t.Fatalf("%d decodes, %d skipped; want 13 and 7", calls, g.Stats().DecodeSkipped)
	}
	// Both spent: nothing decoded, an own message rides the relay lane.
	_ = g.Inspect("m", rpc(7))
	if calls != 13 || g.Stats().OwnAdmitted != 0 {
		t.Fatalf("%d decodes, stats %+v; want 13 and no own admission", calls, g.Stats())
	}
	// Refilled: own copies with own-lane tokens are not charged to the
	// shared budget; a third own copy (own lane empty) is, and overflows.
	now = now.Add(time.Second)
	_ = g.Inspect("m", rpc(7, 7, 7, 1, 1, 1, 1))
	if calls != 20 {
		t.Fatalf("%d decodes, want 20 (all seven: two own free, five shared)", calls)
	}
	if st := g.Stats(); st.OwnAdmitted != 2 || st.OwnOverflow != 1 {
		t.Fatalf("stats %+v, want 2 own admitted and 1 overflow", st)
	}
	// A relayed flood above the shared budget, own message last: still
	// decoded (own-decode allowance) and admitted on the own lane.
	now = now.Add(time.Second)
	_ = g.Inspect("m", rpc(append(relays(10), 7)...))
	if st := g.Stats(); st.OwnAdmitted != 3 {
		t.Fatalf("stats %+v: own message behind a relayed flood not admitted on the own lane", st)
	}
}

// Amendment 2 C, review S3 and the ruling on third review NS1: the guard
// with peer scoring on and a non-zero behaviour penalty weight refuses to
// start, naming both settings; the weight is never zeroed by the guard. The
// operator's --p2p.behaviour-penalty-weight 0 (discovery kept) or
// --p2p.no-discovery satisfies it; a positive weight is always refused.
func TestConsensusGossipGuardRefusesScoring(t *testing.T) {
	params, _ := peerScoringParams()
	if params.BehaviourPenaltyWeight == 0 {
		t.Fatal("BehaviourPenaltyWeight is 0: the test no longer covers the refusal")
	}
	err := (&Service{cfg: &conf.P2PConfig{ConsensusGossipGuard: true}}).checkConsensusGossipGuardScoring()
	if err == nil {
		t.Fatal("guard on with peer scoring on: no error")
	}
	for _, want := range []string{"--p2p.consensus-gossip-guard", "--p2p.behaviour-penalty-weight"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not name %s", err, want)
		}
	}
	if _, nerr := NewService(context.Background(), types.Hash{}, &conf.P2PConfig{ConsensusGossipGuard: true}, conf.NodeConfig{}); nerr == nil {
		t.Fatal("NewService started the guard with peer scoring on")
	}
	zero, neg, pos := 0.0, -3.0, 1.0
	for _, cfg := range []*conf.P2PConfig{
		{ConsensusGossipGuard: true, BehaviourPenaltyWeight: &zero}, // relay: discovery and scoring kept
		{ConsensusGossipGuard: true, NoDiscovery: true},             // allowlisted validator
		{BehaviourPenaltyWeight: &neg},                              // guard off
		{},
	} {
		if err := (&Service{cfg: cfg}).checkConsensusGossipGuardScoring(); err != nil {
			t.Fatalf("%+v: %v", cfg, err)
		}
	}
	if err := (&Service{cfg: &conf.P2PConfig{ConsensusGossipGuard: true, BehaviourPenaltyWeight: &neg}}).checkConsensusGossipGuardScoring(); err == nil {
		t.Fatal("guard on, scoring on, operator weight -3: no error")
	}
	if err := (&Service{cfg: &conf.P2PConfig{BehaviourPenaltyWeight: &pos}}).checkConsensusGossipGuardScoring(); err == nil {
		t.Fatal("positive weight accepted")
	}
	// The setting reaches the router's parameters; unset keeps the default.
	if p, _ := (&Service{cfg: &conf.P2PConfig{BehaviourPenaltyWeight: &zero}}).scoringParams(); p.BehaviourPenaltyWeight != 0 {
		t.Fatalf("operator weight 0 not applied: %v", p.BehaviourPenaltyWeight)
	}
	if p, _ := (&Service{cfg: &conf.P2PConfig{}}).scoringParams(); p.BehaviourPenaltyWeight != params.BehaviourPenaltyWeight {
		t.Fatal("unset weight changed the default")
	}
}

// Third review NS2: an unknown peer's new relay bucket starts at a quarter
// of the burst; a known peer (mapped or trusted) starts full and never
// shares the overflow entry, even with the maps at their cap.
func TestConsensusGossipGuardNewPeerFill(t *testing.T) {
	g := NewConsensusGossipGuard(ConsensusGossipGuardConfig{Budget: 8, Window: time.Second})
	now := time.Unix(1000, 0)
	g.now = func() time.Time { return now }
	topic := "/n42/01020304/" + GossipHotStuffConsensusMessage + "/ssz_snappy"
	g.SetTrustedPeers(func(p peer.ID) bool { return p == "validator" })
	g.SetSignerLane(func(string, []byte) (int, bool) { return 0, false }, map[peer.ID]int{"member": 1})
	kept := func(p peer.ID, n int) int {
		rpc := &pubsub.RPC{}
		for i := 0; i < n; i++ {
			rpc.Publish = append(rpc.Publish, &pb.Message{Topic: &topic, Data: []byte{byte(i)}})
		}
		_ = g.Inspect(p, rpc)
		return len(rpc.Publish)
	}
	if n := kept("stranger", 8); n != 2 {
		t.Fatalf("unknown peer kept %d of 8, want 2 (a quarter of the burst)", n)
	}
	for _, p := range []peer.ID{"validator", "member"} {
		if n := kept(p, 8); n != 8 {
			t.Fatalf("%s kept %d of 8, want the full burst", p, n)
		}
	}
	// Fill the map with churn ids, then spend the overflow bucket.
	for i := 0; i < consensusGuardMaxPeers+10; i++ {
		kept(peer.ID(fmt.Sprintf("churn-%d", i)), 8)
	}
	g.mu.Lock()
	delete(g.buckets, "validator")
	delete(g.buckets, "member")
	g.mu.Unlock()
	for _, p := range []peer.ID{"validator", "member"} {
		if n := kept(p, 8); n != 8 {
			t.Fatalf("%s kept %d of 8 with the map at its cap: put in the overflow entry", p, n)
		}
	}
	if n := kept("late-stranger", 8); n != 0 {
		t.Fatalf("unknown peer above the cap kept %d, want 0 (spent overflow entry)", n)
	}
}

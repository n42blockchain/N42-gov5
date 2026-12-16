// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// gvForgedVote is a vote naming voter but signed with another key.
func gvForgedVote(setup *testSetup, e *ConsensusEngine, view ViewNumber, voter ValidatorIndex, hash types.Hash) *ConsensusMsg {
	other := (int(voter) + 1) % len(setup.keys)
	sig := setup.keys[other].Sign(e.voteSigningMessage(view, hash)).Marshal()
	return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: view, BlockHash: hash, Voter: voter, Signature: sig}}
}

func gvService(t *testing.T, members ...peer.ID) (*testSetup, *ConsensusEngine, *Service, chan [2]any) {
	t.Helper()
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetProfile1(setup.vs)
	s := vtfService(t, e)
	var cuts chan [2]any
	if len(members) > 0 {
		s.memberGate, cuts = mgTestGate(t, members...)
	}
	return setup, e, s, cuts
}

// Gossip is verified before it is forwarded, whoever relayed it: an honest
// vote relayed by a non-member is accepted; a forged one is ignored and
// counted against the relay; a member relaying forgeries is never cut off;
// a non-member past its failure budget is cut off, and then ignored before
// decode.
func TestGossipVerifyBeforeForward(t *testing.T) {
	setup, e, s, cuts := gvService(t, "member")
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, make(chan lateGossip, 4))
	ctx := context.Background()
	v := e.CurrentView()
	honest := vtfGossip(t, vtfVote(setup, e, v, 1, types.Hash{0x22}))
	forged := vtfGossip(t, gvForgedVote(setup, e, v, 1, types.Hash{0x23}))

	if r := val(ctx, "stranger", vtfPubsubMsg(honest, false)); r != pubsub.ValidationAccept {
		t.Fatalf("honest vote via a non-member: %v, want accept", r)
	}
	if r := val(ctx, "member", vtfPubsubMsg(forged, false)); r != pubsub.ValidationIgnore {
		t.Fatalf("forged vote via a member: %v, want ignore", r)
	}
	// A member relaying forgeries far past the budget is only counted.
	for i := 0; i < 100; i++ {
		val(ctx, "member", vtfPubsubMsg(forged, false))
	}
	mgNoCut(t, cuts)
	if s.memberGate.isCut("member", time.Now()) {
		t.Fatal("member cut off for what it relayed")
	}
	// A non-member: cut at the failure past its budget.
	for i := 0; i < int(gossipFailBurst); i++ {
		if r := val(ctx, "stranger", vtfPubsubMsg(forged, false)); r != pubsub.ValidationIgnore {
			t.Fatalf("forgery %d: %v, want ignore", i, r)
		}
	}
	mgNoCut(t, cuts)
	val(ctx, "stranger", vtfPubsubMsg(forged, false))
	mgCut(t, cuts, "stranger", time.Minute)
	// Cut off: even an honest message is ignored, before decode.
	forbid := true
	mgProbe(t, s, &forbid)
	if r := val(ctx, "stranger", vtfPubsubMsg(honest, false)); r != pubsub.ValidationIgnore {
		t.Fatalf("cut-off peer: %v, want ignore", r)
	}
	// Own publishes are never verified or counted.
	forbid = false
	if r := val(ctx, "", vtfPubsubMsg(forged, true)); r != pubsub.ValidationAccept {
		t.Fatalf("own publish: %v, want accept", r)
	}
	// Undecodable input counts as a failure too (Reject).
	_, _, s2, cuts2 := gvService(t, "member")
	val2 := s2.consensusTopicValidator(&encoder.SszNetworkEncoder{}, make(chan lateGossip, 4))
	for i := 0; i <= int(gossipFailBurst); i++ {
		if r := val2(ctx, "garbler", vtfPubsubMsg([]byte{0xde, 0xad}, false)); r != pubsub.ValidationReject {
			t.Fatalf("garbage: %v, want reject", r)
		}
	}
	mgCut(t, cuts2, "garbler", time.Minute)
}

// Without a member list nothing is cut off, but forgeries are still not
// forwarded.
func TestGossipVerifyWithoutMemberList(t *testing.T) {
	setup, e, s, _ := gvService(t)
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, make(chan lateGossip, 4))
	ctx := context.Background()
	v := e.CurrentView()
	forged := vtfGossip(t, gvForgedVote(setup, e, v, 2, types.Hash{0x31}))
	for i := 0; i < 100; i++ {
		if r := val(ctx, "anyone", vtfPubsubMsg(forged, false)); r != pubsub.ValidationIgnore {
			t.Fatalf("forgery: %v, want ignore", r)
		}
	}
	if r := val(ctx, "anyone", vtfPubsubMsg(vtfGossip(t, vtfVote(setup, e, v, 2, types.Hash{0x31})), false)); r != pubsub.ValidationAccept {
		t.Fatalf("honest after forgeries: %v, want accept", r)
	}
}

// The pool drops the oldest waiting message of the peer with the most
// waiting messages: a flooding peer evicts its own, never a member's.
func TestGossipVerifierEvictsHeaviestPeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := newGossipVerifier(ctx, 1, 4)
	release := make(chan struct{})
	block := func() error { <-release; return nil }
	results := make(chan [2]any, 64)
	submit := func(from peer.ID) {
		go func() {
			r, _ := v.verify(ctx, from, block)
			results <- [2]any{from, r}
		}()
	}
	waitPending := func(n int) {
		deadline := time.Now().Add(5 * time.Second)
		for v.pendingLen() != n {
			if time.Now().After(deadline) {
				t.Fatalf("pending %d, want %d", v.pendingLen(), n)
			}
			time.Sleep(time.Millisecond)
		}
	}
	submit("flooder") // taken by the worker, blocks
	deadline := time.Now().Add(5 * time.Second)
	for v.verifies.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	submit("member")
	waitPending(1)
	for i := 0; i < 3; i++ {
		submit("flooder")
		waitPending(2 + i)
	}
	for i := 0; i < 20; i++ { // full: each evicts a flooder message
		submit("flooder")
	}
	dropped := map[peer.ID]int{}
	for i := 0; i < 20; i++ {
		r := <-results
		if r[1].(verifyResult) == verifyDropped {
			dropped[r[0].(peer.ID)]++
		}
	}
	if dropped["member"] != 0 || dropped["flooder"] != 20 {
		t.Fatalf("dropped %v, want 20 flooder messages and no member message", dropped)
	}
	close(release)
	for i := 0; i < 5; i++ {
		if r := <-results; r[1].(verifyResult) != verifyOK {
			t.Fatalf("%v: %v, want ok", r[0], r[1])
		}
	}
}

// A non-member floods 5000 forged votes per second (real BLS checks): it is
// cut off after its failure budget, so the checks spent on it are bounded
// by gossipFailBurst + 1 + gossipVerifyWorkers whatever the rate, and a
// member's honest votes, sent alongside, are all accepted.
func TestGossipVerifyFloodBound(t *testing.T) {
	setup, e, s, cuts := gvService(t, "member")
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, make(chan lateGossip, 4))
	ctx := context.Background()
	v := e.CurrentView()
	var forged [][]byte
	for i := 0; i < 64; i++ {
		forged = append(forged, vtfGossip(t, gvForgedVote(setup, e, v, ValidatorIndex(i%4), types.Hash{byte(i), 0x77})))
	}
	var honestSent, honestOK, junkSent atomic.Int64
	var wg sync.WaitGroup
	stop := time.Now().Add(2 * time.Second)
	wg.Add(1)
	go func() { // the member: 100 honest votes per second
		defer wg.Done()
		for i := 0; time.Now().Before(stop); i++ {
			msg := vtfGossip(t, vtfVote(setup, e, v, ValidatorIndex(i%4), types.Hash{0x55, byte(i), byte(i >> 8)}))
			honestSent.Add(1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if val(ctx, "member", vtfPubsubMsg(msg, false)) == pubsub.ValidationAccept {
					honestOK.Add(1)
				}
			}()
			time.Sleep(10 * time.Millisecond)
		}
	}()
	t0 := time.Now()
	var cutAt time.Duration
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for time.Now().Before(stop) { // 5 per millisecond
		<-tick.C
		for k := 0; k < 5; k++ {
			msg := forged[int(junkSent.Add(1))%len(forged)]
			wg.Add(1)
			go func() {
				defer wg.Done()
				val(ctx, "flooder", vtfPubsubMsg(msg, false))
			}()
		}
		if cutAt == 0 && s.memberGate.isCut("flooder", time.Now()) {
			cutAt = time.Since(t0)
		}
	}
	wg.Wait()
	mgCut(t, cuts, "flooder", time.Minute)
	junkChecks := int64(s.gossipVerify.verifies.Load()) - honestSent.Load()
	t.Logf("flooder sent %d in %v, cut after %v; BLS checks on its messages %d (bound %d); dropped unverified %d; member honest %d/%d accepted",
		junkSent.Load(), time.Since(t0).Round(time.Millisecond), cutAt, junkChecks,
		int(gossipFailBurst)+1+gossipVerifyWorkers, s.gossipVerify.dropped.Load(), honestOK.Load(), honestSent.Load())
	if junkChecks > int64(gossipFailBurst)+1+gossipVerifyWorkers {
		t.Fatalf("%d checks spent on the flooder, want at most %d", junkChecks, int(gossipFailBurst)+1+gossipVerifyWorkers)
	}
	if honestOK.Load() != honestSent.Load() {
		t.Fatalf("member: %d of %d honest votes accepted", honestOK.Load(), honestSent.Load())
	}
}

// H1 on real libp2p (gossipsub over mocknet, a - b - c, b's member list is
// {c}): a message first relayed by the non-member a is delivered and
// forwarded, and a forgery relayed by a first does not poison the honest
// message that follows from the member c (the message id covers the signed
// bytes, internal/p2p/message_id.go).
func TestGossipVerifyNonMemberFirstRealLibp2p(t *testing.T) {
	setup := newTestSetup(t, 4)
	mn := mocknet.New()
	t.Cleanup(func() { _ = mn.Close() })
	var hosts [3]*hsTP2P
	for i := range hosts {
		h, err := mn.GenPeer()
		if err != nil {
			t.Fatal(err)
		}
		// The production message id and signing policy
		// (internal/p2p/pubsub.go pubsubOptions).
		genesis := types.Hash{0x94}
		ps, err := pubsub.NewGossipSub(context.Background(), h,
			pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign),
			pubsub.WithNoAuthor(),
			pubsub.WithMessageIdFn(func(m *pubsubpb.Message) string { return p2p.MsgID(genesis, m) }))
		if err != nil {
			t.Fatal(err)
		}
		hosts[i] = &hsTP2P{h: h, ps: ps, topics: make(map[string]*pubsub.Topic)}
	}
	if err := mn.LinkAll(); err != nil {
		t.Fatal(err)
	}
	a, b, c := hosts[0], hosts[1], hosts[2]
	for _, pair := range [][2]*hsTP2P{{a, b}, {b, c}} {
		if _, err := mn.ConnectPeers(pair[0].h.ID(), pair[1].h.ID()); err != nil {
			t.Fatal(err)
		}
	}
	const gossipTopic = "/n42/hotstuff/gossip"
	view := ViewNumber(1)
	leader := int(LeaderForView(view, setup.vs))
	s := hsTNewWiredService(t, setup, leader, mgP2P{b}, gossipTopic, "/n42/hotstuff/rpc")
	s.engine.chainConfig = vtfProfile1Config()
	s.SetMemberGate(MemberGateConfig{Members: []peer.ID{c.h.ID()}})
	eng := s.engine.Engine()
	eng.SetProfile1(setup.vs)
	s.wg.Add(1)
	go s.subscribeMessages()
	t.Cleanup(func() { s.cancel(); s.wg.Wait() })

	fullTopic := gossipTopic + s.engineEncodingSuffix()
	asub, err := a.SubscribeToTopic(fullTopic)
	if err != nil {
		t.Fatal(err)
	}
	csub, err := c.SubscribeToTopic(fullTopic)
	if err != nil {
		t.Fatal(err)
	}
	atopic, _ := a.joinTopic(fullTopic)
	hsTWaitForTopicPeer(t, atopic)
	ctopic, _ := c.joinTopic(fullTopic)
	hsTWaitForTopicPeer(t, ctopic)
	time.Sleep(1500 * time.Millisecond)

	block := types.Hash{0x51, 0x82}
	if err := eng.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: block}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	received := func() int {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.voteStats.received
	}
	waitReceived := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for received() < want && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond)
		if n := received(); n != want {
			t.Fatalf("b's engine received %d votes, want %d", n, want)
		}
	}
	next := func(sub *pubsub.Subscription, want []byte, who string) {
		t.Helper()
		for {
			m, err := sub.Next(ctx)
			if err != nil {
				t.Fatalf("%s did not receive the message: %v", who, err)
			}
			if bytes.Equal(m.Data, want) {
				return
			}
		}
	}
	time.Sleep(300 * time.Millisecond)
	before := received() // b's own vote may count

	// 1. The non-member a relays an honest vote first; the member c sends
	// the same message second. b delivers it once and forwards it to c.
	v1 := vtfGossip(t, vtfVote(setup, eng, view, ValidatorIndex((leader+1)%4), block))
	if err := a.PublishToTopic(ctx, fullTopic, v1); err != nil {
		t.Fatal(err)
	}
	next(csub, v1, "member c (via b)")
	if err := c.PublishToTopic(ctx, fullTopic, v1); err != nil {
		t.Logf("c's duplicate publish: %v", err)
	}
	waitReceived(before + 1)

	// 2. a relays a forgery for voter X first; c then sends X's honest
	// vote. The forgery is not forwarded; the honest vote is delivered and
	// reaches a.
	x := ValidatorIndex((leader + 2) % 4)
	forged := vtfGossip(t, gvForgedVote(setup, eng, view, x, block))
	if err := a.PublishToTopic(ctx, fullTopic, forged); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	v2 := vtfGossip(t, vtfVote(setup, eng, view, x, block))
	if err := c.PublishToTopic(ctx, fullTopic, v2); err != nil {
		t.Fatal(err)
	}
	next(asub, v2, "non-member a (via b)")
	for {
		short, cancelShort := context.WithTimeout(context.Background(), 500*time.Millisecond)
		m, err := csub.Next(short)
		cancelShort()
		if err != nil {
			break
		}
		if bytes.Equal(m.Data, forged) {
			t.Fatal("b forwarded the forgery to c")
		}
	}
	waitReceived(before + 2)
}

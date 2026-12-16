// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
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

// A saturated hop relays an honest vote first, a member relays it second
// (real gossipsub over mocknet, a - b - c, b's members {a, c}, production
// message id). a's checks fill b's per-peer cap, so b keeps a's copy for a
// late check and answers Ignore, which marks the id seen at b; c's copy is
// then a duplicate. The vote is still delivered to b's engine, by the late
// check, once b's workers are free: a message leaves b's pool only with a
// verdict from its content.
func TestGossipVerifySaturatedHopRealLibp2p(t *testing.T) {
	setup := newTestSetup(t, 4)
	mn := mocknet.New()
	t.Cleanup(func() { _ = mn.Close() })
	var hosts [3]*hsTP2P
	genesis := types.Hash{0x94}
	for i := range hosts {
		h, err := mn.GenPeer()
		if err != nil {
			t.Fatal(err)
		}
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
	s.SetMemberGate(MemberGateConfig{Members: []peer.ID{a.h.ID(), c.h.ID()}})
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
	if _, err := c.SubscribeToTopic(fullTopic); err != nil {
		t.Fatal(err)
	}
	atopic, _ := a.joinTopic(fullTopic)
	hsTWaitForTopicPeer(t, atopic)
	ctopic, _ := c.joinTopic(fullTopic)
	hsTWaitForTopicPeer(t, ctopic)
	time.Sleep(1500 * time.Millisecond)

	block := types.Hash{0x51, 0x83}
	if err := eng.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: block}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	received := func() int {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.voteStats.received
	}
	// Warm-up: c's vote reaches a through b (b's validator is in place).
	v0 := vtfGossip(t, vtfVote(setup, eng, view, ValidatorIndex((leader+3)%4), block))
	if err := c.PublishToTopic(ctx, fullTopic, v0); err != nil {
		t.Fatal(err)
	}
	for {
		m, err := asub.Next(ctx)
		if err != nil {
			t.Fatalf("warm-up vote did not reach a: %v", err)
		}
		if bytes.Equal(m.Data, v0) {
			break
		}
	}
	time.Sleep(300 * time.Millisecond)
	before := received()

	// Saturate b's pool for a: every worker busy, a at its per-peer cap.
	gv := s.gossipVerify
	release := make(chan struct{})
	blocked := func() error { <-release; return nil }
	for i := 0; i < gossipVerifyWorkers+gossipVerifyPerPeer; i++ {
		go func() { _, _ = gv.verify(ctx, a.h.ID(), blocked, nil) }()
	}
	deadline := time.Now().Add(5 * time.Second)
	for gv.pendingLen() != gossipVerifyPerPeer {
		if time.Now().After(deadline) {
			t.Fatalf("pending %d, want %d", gv.pendingLen(), gossipVerifyPerPeer)
		}
		time.Sleep(time.Millisecond)
	}
	deferredBefore := gv.deferredN.Load()

	v1 := vtfGossip(t, vtfVote(setup, eng, view, ValidatorIndex((leader+1)%4), block))
	if err := a.PublishToTopic(ctx, fullTopic, v1); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for gv.deferredN.Load() == deferredBefore {
		if time.Now().After(deadline) {
			t.Fatal("a's copy was not kept for a late check")
		}
		time.Sleep(time.Millisecond)
	}
	if err := c.PublishToTopic(ctx, fullTopic, v1); err != nil {
		t.Logf("c's publish: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if n := received(); n != before {
		t.Fatalf("b's engine received %d votes while its workers were busy, want %d", n, before)
	}
	close(release)
	deadline = time.Now().Add(10 * time.Second)
	for received() < before+1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := received(); n != before+1 {
		t.Fatalf("b's engine received %d votes, want %d: the vote relayed first by the saturated hop was lost", n, before+1)
	}
}

// A message pubsub throttled after marking it seen gets a late check: an
// honest one reaches the engine, a forged one is counted against its relay
// and goes nowhere.
func TestGossipVerifyThrottledDeferred(t *testing.T) {
	setup, e, s, _ := gvService(t)
	late := make(chan lateGossip, 4)
	_ = s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, late)
	v := e.CurrentView()
	honest := vtfGossip(t, vtfVote(setup, e, v, 1, types.Hash{0x61}))
	forged := vtfGossip(t, gvForgedVote(setup, e, v, 2, types.Hash{0x62}))
	s.consensusDeferThrottled("relay", forged)
	s.consensusDeferThrottled("relay", []byte{0xde, 0xad})
	s.consensusDeferThrottled("relay", honest)
	select {
	case g := <-late:
		if g.from != "relay" || g.msg.Type != MsgVote || g.msg.Payload.(*Vote).Voter != 1 {
			t.Fatalf("delivered %+v, want voter 1's vote from relay", g)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("throttled honest vote not delivered")
	}
	select {
	case g := <-late:
		t.Fatalf("delivered %+v as well", g)
	case <-time.After(50 * time.Millisecond):
	}
	if n := s.gossipVerify.failures.Load(); n != 2 {
		t.Fatalf("%d failed checks, want 2 (the forgery and the garbage)", n)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"fmt"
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
// a non-member past its failure budget is cut off, and what it delivered
// is still judged on its content.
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
	// Cut off below pubsub (the deny); what it delivered before is still
	// judged on its content: an honest message is accepted.
	honest2 := vtfGossip(t, vtfVote(setup, e, v, 2, types.Hash{0x24}))
	if r := val(ctx, "stranger", vtfPubsubMsg(honest2, false)); r != pubsub.ValidationAccept {
		t.Fatalf("cut-off peer's honest message: %v, want accept", r)
	}
	// Own publishes are never verified or counted.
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

// The pool never answers a message without a check: a member at its cap is
// deferred (and its late check runs once nothing waits), a non-member at
// its cap is cut off and still verified, checks run round-robin over the
// delivering peers, and only the deferred list's bound drops anything, the
// heaviest peer's first.
func TestGossipVerifierDefersNotDrops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := newGossipVerifier(ctx, 1)
	v.pending, v.perPeer, v.defMax = 4, 2, 3
	cutAsked := map[peer.ID]int{}
	v.cutOff = func(pid peer.ID) bool { cutAsked[pid]++; return pid == "stranger" }
	release := make(chan struct{})
	var orderMu sync.Mutex
	var order []peer.ID
	job := func(from peer.ID) func() error {
		return func() error {
			<-release
			orderMu.Lock()
			order = append(order, from)
			orderMu.Unlock()
			return nil
		}
	}
	results := make(chan [2]any, 64)
	submit := func(from peer.ID, after func(error)) {
		go func() {
			r, _ := v.verify(ctx, from, job(from), after)
			results <- [2]any{from, r}
		}()
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(time.Millisecond)
		}
	}
	started := make(chan struct{})
	go func() { // taken by the worker, blocks on release
		r, _ := v.verify(ctx, "member", func() error { close(started); return job("member")() }, nil)
		results <- [2]any{peer.ID("member"), r}
	}()
	<-started
	for i := 0; i < 2; i++ {
		submit("member", nil)
	}
	waitFor("member at its cap", func() bool { return v.pendingLen() == 2 })
	var lateMu sync.Mutex
	late := map[peer.ID]int{}
	after := func(from peer.ID) func(error) {
		return func(err error) {
			if err != nil {
				t.Errorf("deferred check of %s: %v", from, err)
			}
			lateMu.Lock()
			late[from]++
			lateMu.Unlock()
		}
	}
	submit("member", after("member")) // at its cap: deferred, not dropped
	if r := <-results; r[1].(verifyResult) != verifyDeferred {
		t.Fatalf("member at its cap: %v, want deferred", r)
	}
	// A non-member at its cap is cut off, and its messages still wait for
	// a verdict.
	for i := 0; i < 4; i++ {
		submit("stranger", nil)
	}
	waitFor("the stranger's messages to wait", func() bool { return v.pendingLen() == 6 })
	if cutAsked["stranger"] == 0 {
		t.Fatal("non-member at its cap was not cut off")
	}
	submit("relay", nil)
	waitFor("the relay's message to wait", func() bool { return v.pendingLen() == 7 })
	// The cut-off stranger's backlog does not count against the total.
	submit("stranger", nil)
	waitFor("the stranger's next message to wait", func() bool { return v.pendingLen() == 8 })
	submit("relay2", nil)
	waitFor("pool full", func() bool { return v.pendingLen() == 9 })
	// The total (4: two member checks and the relays') reached: the next
	// is deferred; past the deferred bound (3) the heaviest deferred peer
	// loses its oldest.
	for i := 0; i < 3; i++ {
		submit("flooder", after("flooder"))
	}
	for i := 0; i < 3; i++ {
		if r := <-results; r[1].(verifyResult) != verifyDeferred {
			t.Fatalf("pool full: %v, want deferred", r)
		}
	}
	if v.deferredLen() != 3 || v.deferredDropped.Load() != 1 {
		t.Fatalf("deferred %d, dropped %d; want 3 and 1 (the flooder's oldest)", v.deferredLen(), v.deferredDropped.Load())
	}
	close(release)
	for i := 0; i < 10; i++ { // every waited message gets its verdict
		if r := <-results; r[1].(verifyResult) != verifyOK {
			t.Fatalf("%v: %v, want ok", r[0], r[1])
		}
	}
	waitFor("the deferred checks", func() bool {
		lateMu.Lock()
		defer lateMu.Unlock()
		return late["member"] == 1 && late["flooder"] == 2
	})
	// Round-robin: after the running member check, the relay is served
	// before the stranger's backlog ends.
	orderMu.Lock()
	defer orderMu.Unlock()
	relayAt, lastStranger := -1, -1
	for i, p := range order {
		if p == "relay" && relayAt < 0 {
			relayAt = i
		}
		if p == "stranger" {
			lastStranger = i
		}
	}
	if relayAt < 0 || relayAt > lastStranger {
		t.Fatalf("check order %v: the relay waited for the whole backlog", order)
	}
}

// A non-member floods 5000 forged votes per second (real BLS checks): it is
// cut off (its cap or its failure budget) and, as the deny below pubsub
// would, sends nothing after. Every message it delivered gets a verdict
// from its content (a check, or a counted drop at the deferred bound), and a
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
			// One vote per (voter, view): forward_once.go forwards one.
			msg := vtfGossip(t, vtfVote(setup, e, v+ViewNumber(i/4), ValidatorIndex(i%4), types.Hash{0x55, byte(i), byte(i >> 8)}))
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
		if cutAt != 0 {
			continue // denied below pubsub: nothing more arrives
		}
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
	gv := s.gossipVerify
	judged := func() int64 {
		return int64(gv.verifies.Load()) - honestSent.Load() + int64(gv.deferredDropped.Load())
	}
	deadline := time.Now().Add(30 * time.Second)
	for judged() < junkSent.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("flooder sent %d in %v, cut after %v; BLS checks on its messages %d, deferred %d, dropped at the deferred bound %d; member honest %d/%d accepted",
		junkSent.Load(), time.Since(t0).Round(time.Millisecond), cutAt, int64(gv.verifies.Load())-honestSent.Load(),
		gv.deferredN.Load(), gv.deferredDropped.Load(), honestOK.Load(), honestSent.Load())
	if cutAt == 0 || cutAt > time.Second {
		t.Fatalf("flooder cut after %v, want within 1 s", cutAt)
	}
	if judged() != junkSent.Load() {
		t.Fatalf("%d of the flooder's %d messages judged (checked or dropped at the deferred bound)", judged(), junkSent.Load())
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

// Members and non-members never share a budget: with the non-member pool
// and deferred list full, and one member flooding past its own cap and its
// own deferred share, another member's message still waits for its check
// (it is not deferred), and a deferred message of that member is never
// evicted by the others.
func TestGossipVerifierClassesNeverShare(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := newGossipVerifier(ctx, 1)
	v.pending, v.perPeer, v.defMax, v.defPeer = 4, 2, 3, 2
	v.isMember = func(pid peer.ID) bool { return pid == "m1" || pid == "m2" }
	v.cutOff = func(peer.ID) bool { return false } // no gate action here
	release := make(chan struct{})
	blocked := func() error { <-release; return nil }
	started := make(chan struct{})
	go func() { _, _ = v.verify(ctx, "m1", func() error { close(started); return blocked() }, nil) }()
	<-started
	// m2's own deferred message, queued before the floods.
	var lateMu sync.Mutex
	late := map[peer.ID]int{}
	after := func(from peer.ID) func(error) {
		return func(error) { lateMu.Lock(); late[from]++; lateMu.Unlock() }
	}
	v.deferJob("m2", blocked, after("m2"))
	results := make(chan verifyResult, 256)
	submit := func(from peer.ID) {
		go func() { r, _ := v.verify(ctx, from, blocked, after(from)); results <- r }()
	}
	// m1 floods: 2 wait (its cap), the rest are deferred into its own
	// share, which then drops m1's own oldest.
	for i := 0; i < 2; i++ {
		submit("m1")
	}
	deadline := time.Now().Add(5 * time.Second)
	for v.pendingLen() != 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < 10; i++ {
		submit("m1")
	}
	// Non-members fill their pool (4) and their deferred list (3) many
	// times over.
	for i := 0; i < 40; i++ {
		submit(peer.ID(fmt.Sprintf("sybil-%d", i)))
	}
	for i := 0; i < 10+36; i++ {
		if r := <-results; r != verifyDeferred {
			t.Fatalf("flood message %d: %v, want deferred", i, r)
		}
	}
	if n := v.deferredLen(); n != 1+2+3 {
		t.Fatalf("deferred %d, want 6 (m2 1, m1 its share 2, non-members 3)", n)
	}
	// m2's honest message waits for its check.
	m2 := make(chan verifyResult, 1)
	go func() { r, _ := v.verify(ctx, "m2", func() error { return nil }, nil); m2 <- r }()
	select {
	case r := <-m2:
		t.Fatalf("m2 answered %v before the workers were free, want a wait", r)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if r := <-m2; r != verifyOK {
		t.Fatalf("m2: %v, want ok", r)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		lateMu.Lock()
		n := late["m2"]
		lateMu.Unlock()
		if n == 1 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("m2's deferred message was evicted or never checked")
}

// The same through the consensus topic validator: a non-member and one
// flooding member fill everything; an honest vote via another member is
// accepted (delivered and forwarded) once the workers are free.
func TestGossipVerifyMemberNotCrowdedOut(t *testing.T) {
	setup, e, s, _ := gvService(t, "m1", "m2")
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, make(chan lateGossip, 4))
	ctx := context.Background()
	gv := s.gossipVerify
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	blocked := func() error { <-release; return nil }
	var wg sync.WaitGroup
	defer wg.Wait()
	defer free()
	for i := 0; i < gossipVerifyWorkers+gossipVerifyPerPeer+2*gossipDeferredPerMember; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = gv.verify(ctx, "m1", blocked, func(error) {}) }()
	}
	for i := 0; i < gossipVerifyPending+2*gossipDeferredMax; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// One message per sybil: below the per-peer cap, nobody is cut.
			_, _ = gv.verify(ctx, peer.ID(fmt.Sprintf("sybil-%d", i)), blocked, func(error) {})
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for (gv.deferredLen() < gossipDeferredPerMember+gossipDeferredMax) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gv.deferredLen() < gossipDeferredPerMember+gossipDeferredMax {
		t.Fatalf("deferred %d, the floods did not fill the lists", gv.deferredLen())
	}
	honest := vtfGossip(t, vtfVote(setup, e, e.CurrentView(), 2, types.Hash{0x81}))
	res := make(chan pubsub.ValidationResult, 1)
	before := gv.deferredN.Load()
	go func() { res <- val(ctx, "m2", vtfPubsubMsg(honest, false)) }()
	time.Sleep(50 * time.Millisecond)
	if gv.deferredN.Load() != before {
		t.Fatal("the member's honest vote was deferred by the others' floods")
	}
	free()
	select {
	case r := <-res:
		if r != pubsub.ValidationAccept {
			t.Fatalf("honest vote via member m2: %v, want accept", r)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("honest vote via member m2 never judged")
	}
}

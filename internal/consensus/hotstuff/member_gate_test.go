// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

func mgPeerID(t *testing.T) peer.ID {
	t.Helper()
	_, pub, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestParseMemberPeers(t *testing.T) {
	a, b, c := mgPeerID(t), mgPeerID(t), mgPeerID(t)
	got, err := ParseMemberPeers([]string{
		a.String(),
		"/ip4/10.0.0.2/tcp/61016/p2p/" + b.String() + " , " + c.String(),
		"", a.String(), // blank and duplicate entries are skipped
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != a || got[1] != b || got[2] != c {
		t.Fatalf("parsed %v, want [%s %s %s]", got, a, b, c)
	}
	if got, err := ParseMemberPeers(nil); err != nil || len(got) != 0 {
		t.Fatalf("empty list: %v %v, want none", got, err)
	}
	for _, bad := range []string{
		"/ip4/10.0.0.2/tcp/61016", // an address alone names no member
		"not-a-peer-id",
		"/not/a/multiaddr",
	} {
		if _, err := ParseMemberPeers([]string{bad}); err == nil {
			t.Fatalf("%q parsed, want an error", bad)
		}
	}
}

// With no member configured the gate is off: everything is admitted, nothing
// is budgeted, and no service entry point refuses anything.
func TestMemberGateOffWhenEmpty(t *testing.T) {
	g := newMemberGate(MemberGateConfig{PeerRate: 1, PeerBurst: 1}, "self")
	if g.enabled() {
		t.Fatal("gate on with no member")
	}
	now := time.Now()
	for i := 0; i < 10_000; i++ {
		if v := g.admit("anyone", now); v != gateAdmit {
			t.Fatalf("message %d: verdict %d, want admit", i, v)
		}
		if !g.admitMember("anyone") || !g.allowRelay("anyone", now) {
			t.Fatal("gate off refused something")
		}
	}
}

func mgTestGate(t *testing.T, members ...peer.ID) (*memberGate, chan [2]any) {
	t.Helper()
	g := newMemberGate(MemberGateConfig{Members: members, PeerRate: 10, PeerBurst: 20,
		RelayRate: 5, RelayBurst: 10, Deny: time.Minute}, "self")
	cuts := make(chan [2]any, 16)
	g.disconnect = func(pid peer.ID, deny time.Duration) { cuts <- [2]any{pid, deny} }
	return g, cuts
}

// offer sends rate msg/s from pid for d (simulated clock) and returns the
// verdict counts.
func mgOffer(g *memberGate, pid peer.ID, t0 time.Time, rate float64, d time.Duration) (admitted, refused int) {
	step := time.Duration(float64(time.Second) / rate)
	for at := time.Duration(0); at < d; at += step {
		if g.admit(pid, t0.Add(at)) == gateAdmit {
			admitted++
		} else {
			refused++
		}
	}
	return
}

func mgNoCut(t *testing.T, cuts chan [2]any) {
	t.Helper()
	select {
	case c := <-cuts:
		t.Fatalf("unexpected disconnect %v", c)
	case <-time.After(50 * time.Millisecond):
	}
}

func mgCut(t *testing.T, cuts chan [2]any, pid peer.ID, deny time.Duration) {
	t.Helper()
	select {
	case c := <-cuts:
		if c[0].(peer.ID) != pid || c[1].(time.Duration) != deny {
			t.Fatalf("disconnect %v, want %s deny %v", c, pid, deny)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("%s not disconnected", pid)
	}
}

func TestMemberGateRateBoundAndDisconnect(t *testing.T) {
	g, cuts := mgTestGate(t, "m1", "m2")
	t0 := time.Unix(1_800_000_000, 0)

	// A member inside its budget is admitted throughout.
	if a, r := mgOffer(g, "m1", t0, 9, 30*time.Second); r != 0 || a == 0 {
		t.Fatalf("member at 0.9x budget: admitted %d refused %d", a, r)
	}
	// A member at twice its budget for 30 s: the excess is ignored, the
	// member is never disconnected (only far over budget counts).
	if a, r := mgOffer(g, "m2", t0, 20, 30*time.Second); r == 0 || a < 300 {
		t.Fatalf("member at 2x budget: admitted %d refused %d", a, r)
	}
	mgNoCut(t, cuts)
	// A short burst far over budget: ignored, not disconnected.
	g2, cuts2 := mgTestGate(t, "m1")
	mgOffer(g2, "m1", t0, 1000, 5*time.Second)
	mgNoCut(t, cuts2)
	// Far over budget (5x) for longer than memberStreak: disconnected,
	// never denied.
	mgOffer(g2, "m1", t0.Add(5*time.Second), 50, 7*time.Second)
	mgCut(t, cuts2, "m1", 0)

	// A non-member is ignored whatever its rate, and its input never
	// reaches the bucket verdict as admitted.
	if a, _ := mgOffer(g, "follower", t0, 5, 30*time.Second); a != 0 {
		t.Fatalf("non-member admitted %d times", a)
	}
	// ...but a non-member relaying at an honest rate is not disconnected.
	mgNoCut(t, cuts)
	// A non-member over its budget for nonMemberStreak: disconnected and
	// denied.
	mgOffer(g, "flooder", t0, 1000, 1500*time.Millisecond)
	mgCut(t, cuts, "flooder", time.Minute)
	if g.disconnects.Load() != 1 || g.nonMemberIgnored.Load() == 0 || g.overBudget.Load() == 0 {
		t.Fatalf("counters: disconnects %d nonMember %d overBudget %d",
			g.disconnects.Load(), g.nonMemberIgnored.Load(), g.overBudget.Load())
	}
	// This node itself is always admitted.
	if a, r := mgOffer(g, "self", t0, 1000, 2*time.Second); r != 0 || a == 0 {
		t.Fatalf("self: admitted %d refused %d", a, r)
	}
}

func TestMemberGateRelayBudget(t *testing.T) {
	g, _ := mgTestGate(t, "m1", "m2", "m3")
	t0 := time.Unix(1_800_000_000, 0)
	for _, p := range []peer.ID{"m1", "m2", "m3"} {
		g.admit(p, t0) // known peers
	}
	relay := func(p peer.ID, k int) (n int) {
		for i := 0; i < k; i++ {
			if g.allowRelay(p, t0) {
				n++
			}
		}
		return
	}
	// One peer gets at most its share (half of the burst of 10).
	if n := relay("m1", 100); n != 5 {
		t.Fatalf("one peer relayed %d, want its share 5", n)
	}
	// Another peer still gets its share; the global bucket is then empty.
	if n := relay("m2", 100); n != 5 {
		t.Fatalf("second peer relayed %d, want 5", n)
	}
	if n := relay("m3", 100); n != 0 {
		t.Fatalf("third peer relayed %d past the global budget, want 0", n)
	}
	if !g.allowRelay("m3", t0.Add(time.Second)) {
		t.Fatal("relay budget did not refill")
	}
	// A relay budget above half the per-peer budget is lowered.
	h := newMemberGate(MemberGateConfig{Members: []peer.ID{"m"}, PeerRate: 100, PeerBurst: 400, RelayRate: 300, RelayBurst: 900}, "self")
	if h.cfg.RelayRate != 50 || h.cfg.RelayBurst != 200 {
		t.Fatalf("relay budget %v/%v, want lowered to 50/200", h.cfg.RelayRate, h.cfg.RelayBurst)
	}
}

// mgProbe makes every decode on s fail the test (when forbid) and counts them.
func mgProbe(t *testing.T, s *Service, forbid *bool) *int {
	n := new(int)
	s.decodeProbe = func(entry string) {
		if *forbid {
			panic(fmt.Sprintf("decode reached on %s for a gated input", entry))
		}
		*n++
	}
	return n
}

// Gossip topic validator: a non-member's or an over-budget peer's message is
// Ignored before decode; a member's is decoded.
func TestMemberGateGossipIgnoresBeforeDecode(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetProfile1(setup.vs)
	s := vtfService(t, e)
	s.memberGate, _ = mgTestGate(t, "member")
	forbid := true
	n := mgProbe(t, s, &forbid)
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, make(chan lateGossip, 4))
	ctx := context.Background()
	good := vtfGossip(t, vtfVote(setup, e, e.CurrentView(), 1, types.Hash{0x22}))
	for i := 0; i < 100; i++ {
		if r := val(ctx, "stranger", vtfPubsubMsg(good, false)); r != pubsub.ValidationIgnore {
			t.Fatalf("non-member: %v, want ignore", r)
		}
	}
	forbid = false
	if r := val(ctx, "member", vtfPubsubMsg(good, false)); r != pubsub.ValidationAccept || *n != 1 {
		t.Fatalf("member: %v after %d decodes, want accept after 1", r, *n)
	}
	// Over budget (burst 20): Ignored before decode.
	for i := 0; i < 19; i++ {
		val(ctx, "member", vtfPubsubMsg(good, false))
	}
	forbid = true
	if r := val(ctx, "member", vtfPubsubMsg(good, false)); r != pubsub.ValidationIgnore {
		t.Fatalf("member over budget: %v, want ignore", r)
	}
}

// Relay budget: past it a relayed message reaches the engine (late loop)
// but is Ignored, so pubsub does not forward it.
func TestMemberGateGossipRelayBudgetDeliversLocally(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetProfile1(setup.vs)
	s := vtfService(t, e)
	s.memberGate = newMemberGate(MemberGateConfig{Members: []peer.ID{"member"}, RelayRate: 1, RelayBurst: 1}, "self")
	late := make(chan lateGossip, 4)
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, late)
	ctx := context.Background()
	v := e.CurrentView()
	if r := val(ctx, "member", vtfPubsubMsg(vtfGossip(t, vtfVote(setup, e, v, 1, types.Hash{1})), false)); r != pubsub.ValidationAccept {
		t.Fatalf("first relayed: %v, want accept", r)
	}
	if r := val(ctx, "member", vtfPubsubMsg(vtfGossip(t, vtfVote(setup, e, v, 2, types.Hash{2})), false)); r != pubsub.ValidationIgnore {
		t.Fatalf("over the relay budget: %v, want ignore", r)
	}
	if len(late) != 1 {
		t.Fatalf("%d handed to the engine past the budget, want 1", len(late))
	}
}

// Rotor (/hotstuff_direct) stream: gated before decode.
func TestMemberGateRotorIgnoresBeforeDecode(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	p0, _ := hsTMocknetPair(t)
	s := NewService(&HotStuff{engine: e}, p0, nil, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc")
	t.Cleanup(s.cancel)
	s.memberGate, _ = mgTestGate(t, "member")
	forbid := true
	n := mgProbe(t, s, &forbid)
	garbage := []byte{0xde, 0xad, 0xbe, 0xef}
	for i := 0; i < 50; i++ {
		s.handleRotorStream(p0, garbage, "stranger")
	}
	forbid = false
	s.handleRotorStream(p0, garbage, "member")
	if *n != 1 {
		t.Fatalf("member input decoded %d times, want 1", *n)
	}
}

// AM42 consensus_msg stream: a non-member's request is answered 0 before
// decode and uses no rate-limit entry.
func TestMemberGateConsensusMsgIgnoresBeforeDecode(t *testing.T) {
	id := H2V4ChainIdentity{ChainID: 94}
	s := &Service{ctx: context.Background(), h2V4Identity: &id,
		consensusMsgLimit: newConsensusMsgLimiter(func() time.Duration { return time.Second })}
	s.memberGate, _ = mgTestGate(t, "member")
	forbid := true
	n := mgProbe(t, s, &forbid)
	env := make([]byte, consensusMsgKeyBytes+8)
	binary.LittleEndian.PutUint64(env[h2V4HeaderSize+5:], 7)
	for i := 0; i < 50; i++ {
		if a := s.handleConsensusMsgAt(env, "stranger", time.Now()); a != consensusMsgTaken {
			t.Fatalf("non-member answered %d, want 0", a)
		}
	}
	if len(s.consensusMsgLimit.peers) != 0 {
		t.Fatal("a non-member request took a rate-limit entry")
	}
	forbid = false
	s.handleConsensusMsgAt(env, "member", time.Now())
	if *n != 1 {
		t.Fatalf("member input decoded %d times, want 1", *n)
	}
}

// mgP2P is hsTP2P with the pubsub router and the host's peer id exposed, as
// the node's P2P adapter does.
type mgP2P struct{ *hsTP2P }

func (p mgP2P) PubSub() *pubsub.PubSub { return p.ps }
func (p mgP2P) PeerID() peer.ID        { return p.h.ID() }

// End to end over gossipsub on a line a - b - c, b gated with c as its only
// member: a non-member's vote is neither handled on b nor forwarded to c;
// b's own publish and a member's message still reach the non-member a.
func TestMemberGateGossipEndToEnd(t *testing.T) {
	setup := newTestSetup(t, 4)
	mn := mocknet.New()
	t.Cleanup(func() { _ = mn.Close() })
	var hosts [3]*hsTP2P
	for i := range hosts {
		h, err := mn.GenPeer()
		if err != nil {
			t.Fatal(err)
		}
		hosts[i] = newHsTP2P(t, h)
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
	if !s.memberGate.enabled() || s.memberGate.self != b.h.ID() {
		t.Fatal("gate not configured with b's own id")
	}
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	received := func() int {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.voteStats.received
	}

	// 1. Non-member a publishes a valid vote: b ignores it before decode.
	fromA := vtfGossip(t, vtfVote(setup, eng, view, ValidatorIndex((leader+1)%4), block))
	if err := a.PublishToTopic(ctx, fullTopic, fromA); err != nil {
		t.Fatal(err)
	}
	if _, err := asub.Next(ctx); err != nil { // a's own copy
		t.Fatal(err)
	}
	short, cancelShort := context.WithTimeout(context.Background(), 700*time.Millisecond)
	if m, err := csub.Next(short); err == nil {
		t.Fatalf("c received %x, a non-member's message forwarded by b", m.Data)
	}
	cancelShort()
	if n := received(); n != 0 {
		t.Fatalf("b's engine received %d votes from a non-member, want 0", n)
	}

	// 2. b publishes its own message: the non-member a receives it.
	own := vtfGossip(t, vtfVote(setup, eng, view, ValidatorIndex(leader), block))
	if err := b.PublishToTopic(ctx, fullTopic, own); err != nil {
		t.Fatal(err)
	}
	if m, err := asub.Next(ctx); err != nil || !bytes.Equal(m.Data, own) {
		t.Fatalf("non-member a did not receive b's own publish: %v", err)
	}

	time.Sleep(300 * time.Millisecond)
	before := received() // b's own copy may count

	// 3. Member c publishes: b handles it and forwards it to a.
	fromC := vtfGossip(t, vtfVote(setup, eng, view, ValidatorIndex((leader+2)%4), block))
	if err := c.PublishToTopic(ctx, fullTopic, fromC); err != nil {
		t.Fatal(err)
	}
	for {
		m, err := asub.Next(ctx)
		if err != nil {
			t.Fatalf("non-member a did not receive the member's message via b: %v", err)
		}
		if bytes.Equal(m.Data, fromC) {
			break
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for received() < before+1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n := received() - before; n != 1 {
		t.Fatalf("b's engine received %d votes from the member, want 1", n)
	}
}

// Pubsub messages carry no author (StrictNoSign, WithNoAuthor), so a gate
// charges the delivering peer: an honest relay is charged for what it
// forwards. A Byzantine member B flooding the honest member M1 for 30 s at
// 20k msg/s: M1 forwards at most its relay budget, which is half the budget
// M2 gives M1, so M2 never refuses M1 (own and honest relayed traffic
// included) and never disconnects it; B is disconnected by M1.
func TestMemberGateHonestRelayNeverChargedOverBudget(t *testing.T) {
	members := []peer.ID{"B", "M1", "M2", "M3"}
	m1 := newMemberGate(MemberGateConfig{Members: members}, "M1")
	m2 := newMemberGate(MemberGateConfig{Members: members}, "M2")
	cuts1, cuts2 := make(chan peer.ID, 64), make(chan peer.ID, 64)
	m1.disconnect = func(pid peer.ID, _ time.Duration) { cuts1 <- pid }
	m2.disconnect = func(pid peer.ID, _ time.Duration) { cuts2 <- pid }
	t0 := time.Unix(1_800_000_000, 0)
	var forwarded, refusedAtM2, bAdmitted int
	forward := func(now time.Time) {
		forwarded++
		if m2.admit("M1", now) != gateAdmit {
			refusedAtM2++
		}
	}
	for ms := 0; ms < 30_000; ms++ {
		now := t0.Add(time.Duration(ms) * time.Millisecond)
		for k := 0; k < 20; k++ { // B: 20k msg/s
			if m1.admit("B", now) == gateAdmit {
				bAdmitted++
				if m1.allowRelay("B", now) {
					forward(now)
				}
			}
		}
		if ms%5 == 0 { // honest traffic relayed from M3: 200 msg/s
			if m1.admit("M3", now) == gateAdmit && m1.allowRelay("M3", now) {
				forward(now)
			}
		}
		if ms%20 == 0 { // M1's own messages: 50 msg/s, never budgeted at M1
			forward(now)
		}
	}
	t.Logf("B admitted at M1 %d (of 600000), M1 forwarded %d to M2, M2 refused M1 %d", bAdmitted, forwarded, refusedAtM2)
	if refusedAtM2 != 0 {
		t.Fatalf("M2 refused %d messages from the honest relay M1", refusedAtM2)
	}
	select {
	case pid := <-cuts2:
		t.Fatalf("M2 disconnected %s", pid)
	case pid := <-cuts1:
		if pid != "B" {
			t.Fatalf("M1 disconnected %s, want B", pid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("M1 never disconnected the flooding member B")
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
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
		if !g.admitMember("anyone") {
			t.Fatal("gate off refused something")
		}
	}
}

func mgTestGate(t *testing.T, members ...peer.ID) (*memberGate, chan [2]any) {
	t.Helper()
	g := newMemberGate(MemberGateConfig{Members: members, PeerRate: 10, PeerBurst: 20,
		Deny: time.Minute}, "self")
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

// "<index>=" entries name the member's validator index; a bad index is an
// error.
func TestParseMemberPeerListIndexes(t *testing.T) {
	a, b := mgPeerID(t), mgPeerID(t)
	ids, idx, err := ParseMemberPeerList([]string{"2=" + a.String(), "/ip4/10.0.0.1/tcp/1/p2p/" + b.String()})
	if err != nil || len(ids) != 2 || idx[a] != 2 || len(idx) != 1 {
		t.Fatalf("ids %v indexes %v err %v", ids, idx, err)
	}
	if _, _, err := ParseMemberPeerList([]string{"x=" + a.String()}); err == nil {
		t.Fatal("bad index accepted")
	}
	if ids, err := ParseMemberPeers([]string{"5=" + b.String()}); err != nil || len(ids) != 1 || ids[0] != b {
		t.Fatalf("ParseMemberPeers with an index: %v %v", ids, err)
	}
}

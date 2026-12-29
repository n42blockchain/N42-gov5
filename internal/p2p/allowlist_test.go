// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
)

// alLog collects the allowlist's ERROR lines of one Service.
type alLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *alLog) log(msg string, ctx ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprint(append([]interface{}{msg}, ctx...)...))
}

func (l *alLog) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

func (l *alLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// countBoth counts the lines containing both a and b.
func (l *alLog) countBoth(a, b string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, s := range l.lines {
		if strings.Contains(s, a) && strings.Contains(s, b) {
			n++
		}
	}
	return n
}

func alGauge(g prometheus.Gauge) float64 {
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		return -1
	}
	return m.GetGauge().GetValue()
}

// alLive builds a real, loopback-only Service (TCP on 127.0.0.1, port 0,
// discovery off). prepare runs before Start (the node sets the allowlist
// there too).
func alLive(t *testing.T, prepare func(s *Service)) *Service {
	t.Helper()
	dir := t.TempDir()
	cfg := &conf.P2PConfig{DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 40, NoDiscovery: true}
	s, err := NewService(context.Background(), types.Hash{0x94}, cfg, conf.NodeConfig{DataDir: dir})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if prepare != nil {
		prepare(s)
	}
	s.Start()
	t.Cleanup(func() {
		_ = s.Stop()
		_ = s.host.Close()
	})
	return s
}

func alConnect(a, b *Service) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return a.host.Connect(ctx, peer.AddrInfo{ID: b.host.ID(), Addrs: b.host.Addrs()})
}

// alGone waits until a has no connection to b.
func alGone(t *testing.T, a, b *Service) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for a.host.Network().Connectedness(b.host.ID()) == network.Connected && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if a.host.Network().Connectedness(b.host.ID()) == network.Connected {
		t.Fatalf("%s still connected to %s, which is off its allowlist", a.host.ID(), b.host.ID())
	}
}

func alRandomID(t *testing.T) peer.ID {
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

// The gater refuses a peer off the list in all three intercepts, admits
// the members, the extra ids and the static peers, and never lists itself.
func TestConnectionAllowlistGater(t *testing.T) {
	member, relay, static, stranger := alRandomID(t), alRandomID(t), alRandomID(t), alRandomID(t)
	s := alLive(t, func(s *Service) {
		s.protectedPeers[static] = struct{}{} // --p2p.peer, as NewService fills it
		s.SetConnectionAllowlist([]peer.ID{member, s.host.ID()}, nil, []peer.ID{relay})
	})
	addr := multiaddr.StringCast("/ip4/10.0.0.9/tcp/61016")
	for _, pid := range []peer.ID{member, relay, static} {
		if !s.InterceptPeerDial(pid) || !s.InterceptAddrDial(pid, addr) ||
			!s.InterceptSecured(network.DirInbound, pid, nil) || !s.InterceptSecured(network.DirOutbound, pid, nil) {
			t.Fatalf("configured peer %s refused", pid)
		}
	}
	before := s.allowlistRefused.Load()
	if s.InterceptPeerDial(stranger) || s.InterceptAddrDial(stranger, addr) ||
		s.InterceptSecured(network.DirInbound, stranger, nil) || s.InterceptSecured(network.DirOutbound, stranger, nil) {
		t.Fatal("peer off the list admitted")
	}
	if got := s.allowlistRefused.Load() - before; got != 4 {
		t.Fatalf("%d refusals counted, want 4", got)
	}
	a := s.allowlist.Load()
	if _, self := a.ids[s.host.ID()]; self || len(a.ids) != 3 || len(a.members) != 1 {
		t.Fatalf("list %v members %v: want member, relay and static peer, not self", a.ids, a.members)
	}
	if alGauge(allowlistEmptyGauge) != 0 || alGauge(allowlistSizeGauge) != 3 {
		t.Fatal("allowlist gauges not set")
	}
}

// Without a member or allow-peer id the validator starts without the
// allowlist (everyone admitted, as before), sets the gauge and logs an
// ERROR line every allowlistEmptyEvery.
func TestConnectionAllowlistEmptyErrorEveryMinute(t *testing.T) {
	if allowlistEmptyEvery != time.Minute {
		t.Fatalf("empty-list ERROR period %v, the ruling says every minute", allowlistEmptyEvery)
	}
	defer func(d time.Duration) { allowlistEmptyEvery = d }(allowlistEmptyEvery)
	allowlistEmptyEvery = 50 * time.Millisecond
	var l alLog
	s := alLive(t, func(s *Service) {
		s.allowlistLog = l.log
		s.SetConnectionAllowlist(nil, nil, nil)
	})
	if s.allowlist.Load() != nil || !s.InterceptPeerDial(alRandomID(t)) {
		t.Fatal("empty list enforced")
	}
	if alGauge(allowlistEmptyGauge) != 1 {
		t.Fatal("empty-list gauge not set")
	}
	deadline := time.Now().Add(5 * time.Second)
	for l.count("WITHOUT a connection allowlist") < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := l.count("WITHOUT a connection allowlist"); n < 3 {
		t.Fatalf("%d empty-list ERROR lines, want one at start and one every period", n)
	}
	// The line tells the operator R7 is what protects the node meanwhile.
	if n := l.count("consensus ports must stay closed to non-members (runbook R7) until --consensus.member-peers/--p2p.allow-peers are set"); n < 3 {
		t.Fatalf("%d empty-list ERROR lines name runbook R7, want every one", n)
	}
}

// Point 8, item 1, on real libp2p (TCP on loopback, the production message
// id): a peer off the validator's list cannot connect in either direction,
// so nothing it sends reaches the validator's pubsub (no stream, so no
// seen-cache entry); an honest message it sent first is still delivered
// when a member sends it.
func TestConnectionAllowlistRefusesStrangerSeenCache(t *testing.T) {
	member := alLive(t, nil)
	stranger := alLive(t, nil)
	var connectedFromStranger atomic.Int64
	var warns alLog
	v := alLive(t, func(s *Service) {
		s.allowlistWarnLog = warns.log
		s.SetConnectionAllowlist([]peer.ID{member.host.ID()}, nil, nil)
		s.host.Network().Notify(&network.NotifyBundle{ConnectedF: func(_ network.Network, c network.Conn) {
			if c.RemotePeer() == stranger.host.ID() {
				connectedFromStranger.Add(1)
			}
		}})
	})
	const topic = "/n42/msg/shard/0"
	var fromStranger, seen atomic.Int64
	if err := v.pubsub.RegisterTopicValidator(topic, func(_ context.Context, from peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		seen.Add(1)
		if from == stranger.host.ID() || m.ReceivedFrom == stranger.host.ID() {
			fromStranger.Add(1)
		}
		return pubsub.ValidationAccept
	}); err != nil {
		t.Fatal(err)
	}
	sub, err := v.SubscribeToTopic(topic)
	if err != nil {
		t.Fatal(err)
	}
	stTopic, err := stranger.JoinTopic(topic)
	if err != nil {
		t.Fatal(err)
	}
	mTopic, err := member.JoinTopic(topic)
	if err != nil {
		t.Fatal(err)
	}

	// The stranger dials the validator and the validator dials it: both
	// refused, and no connection ever completes at the validator.
	// (The stranger's Connect may return before the validator's refusal
	// reaches it: libp2p's dialer can finish its muxer negotiation first.
	// The connection is closed by the validator and never completes there.)
	_ = alConnect(stranger, v)
	alGone(t, stranger, v)
	if err := alConnect(v, stranger); err == nil {
		t.Fatal("validator dialled the stranger")
	}
	if v.allowlistRefused.Load() == 0 {
		t.Fatal("no refusal counted")
	}
	// The refused inbound connection is logged at WARN with the peer id,
	// once per peer per minute however often it redials.
	for i := 0; i < 5; i++ {
		_ = alConnect(stranger, v)
	}
	alGone(t, stranger, v)
	if n := warns.count(stranger.host.ID().String()); n != 1 {
		t.Fatalf("%d WARN lines for the refused stranger, want 1", n)
	}
	// The stranger sends the honest vote first.
	vote := []byte("honest vote, view 7, signed by validator 2")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := stTopic.Publish(ctx, vote); err != nil {
		t.Fatal(err)
	}
	// Then the member connects and sends the same bytes (the same pubsub id).
	if err := alConnect(member, v); err != nil {
		t.Fatalf("member refused: %v", err)
	}
	waitForTopicPeer(t, mTopic)
	if err := mTopic.Publish(ctx, vote); err != nil {
		t.Fatal(err)
	}
	got, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("honest vote not delivered after the member sent it: %v", err)
	}
	if string(got.Data) != string(vote) || got.ReceivedFrom != member.host.ID() {
		t.Fatalf("delivered %q from %s, want the vote from the member", got.Data, got.ReceivedFrom)
	}
	if fromStranger.Load() != 0 || connectedFromStranger.Load() != 0 {
		t.Fatalf("stranger reached the validator: %d messages, %d connections", fromStranger.Load(), connectedFromStranger.Load())
	}
	if v.host.Network().Connectedness(stranger.host.ID()) == network.Connected {
		t.Fatal("stranger connected")
	}
	if seen.Load() != 1 {
		t.Fatalf("validator validated %d messages, want the member's one", seen.Load())
	}
}

// Point 8, item 3, at the connection layer: seven validators with lists,
// one of whom restarted with a new peer id that the others' lists do not
// carry (a stale peer id). The six stay fully connected; each of them logs
// an ERROR line naming the stale id and no other, and sets the gauge; the
// restarted validator, refused by everyone, logs one for each of the six.
func TestConnectionAllowlistStaleMemberError(t *testing.T) {
	if allowlistStaleAfter != 60*time.Second {
		t.Fatalf("stale-member threshold %v, the ruling says 60 s", allowlistStaleAfter)
	}
	defer func(a, w time.Duration) { allowlistStaleAfter, allowlistWatchEvery = a, w }(allowlistStaleAfter, allowlistWatchEvery)
	allowlistStaleAfter, allowlistWatchEvery = 300*time.Millisecond, 20*time.Millisecond

	const n = 7
	keys := make([]*Service, n)
	stale := alRandomID(t) // node 6's id before its restart
	// Build the hosts first (ids), then install the lists before Start.
	type pending struct {
		s   *Service
		log *alLog
	}
	nodes := make([]pending, n)
	ids := make([]peer.ID, n)
	for i := range nodes {
		dir := t.TempDir()
		cfg := &conf.P2PConfig{DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 40, NoDiscovery: true}
		s, err := NewService(context.Background(), types.Hash{0x94}, cfg, conf.NodeConfig{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Stop(); _ = s.host.Close() })
		nodes[i] = pending{s: s, log: &alLog{}}
		ids[i] = s.host.ID()
		keys[i] = s
	}
	for i, nd := range nodes {
		members := append([]peer.ID(nil), ids...)
		if i != n-1 {
			members[n-1] = stale // the others still list node 6's old id
		}
		nd.s.allowlistLog = nd.log.log
		labels := make(map[peer.ID]string, n)
		for j, id := range members {
			labels[id] = fmt.Sprintf("validator %d", j)
		}
		nd.s.SetConnectionAllowlist(members, labels, nil)
		nd.s.Start()
	}
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			err := alConnect(keys[i], keys[j])
			if i == n-1 || j == n-1 {
				alGone(t, keys[i], keys[j])
				alGone(t, keys[j], keys[i])
			} else if err != nil {
				t.Fatalf("connect %d-%d: %v", i, j, err)
			}
		}
	}
	// Forming the mesh can take longer than the shortened stale interval
	// under -race. Check only reports made after all connection attempts.
	for _, nd := range nodes {
		nd.log.mu.Lock()
		nd.log.lines = nil
		nd.log.mu.Unlock()
	}
	deadline := time.Now().Add(10 * time.Second)
	ready := func() bool {
		for i, nd := range nodes {
			want := 1
			if i == n-1 {
				want = n - 1
			}
			if nd.log.count("not connected") < want {
				return false
			}
		}
		return true
	}
	for !ready() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	for i, nd := range nodes[:n-1] {
		if c := nd.log.countBoth("not connected", stale.String()); c == 0 || nd.log.countBoth("not connected", fmt.Sprintf("validator %d", n-1)) == 0 {
			t.Errorf("validator %d logged no ERROR naming validator %d and the stale id", i, n-1)
		}
		for j, id := range ids[:n-1] {
			if c := nd.log.countBoth("not connected", id.String()); c != 0 {
				t.Errorf("validator %d logged %d ERROR lines for connected member %d", i, c, j)
			}
			if j != i && nd.s.host.Network().Connectedness(id) != network.Connected {
				t.Errorf("validators %d and %d not connected", i, j)
			}
		}
	}
	for j, id := range ids[:n-1] {
		if nodes[n-1].log.countBoth("not connected", id.String()) == 0 {
			t.Errorf("restarted validator logged no ERROR for member %d", j)
		}
	}
	if alGauge(allowlistStaleGauge) < 1 {
		t.Error("unconnected-member gauge not set")
	}
	// The ERROR keeps repeating (every allowlistStaleAfter, 300 ms here)
	// while the member stays unconnected.
	deadline = time.Now().Add(5 * time.Second)
	for nodes[0].log.countBoth("not connected", stale.String()) < 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if c := nodes[0].log.countBoth("not connected", stale.String()); c < 3 {
		t.Errorf("stale-member ERROR logged %d times in 5 s at a 300 ms period, want it repeated", c)
	}
}

func TestParsePeerIDs(t *testing.T) {
	a, b := alRandomID(t), alRandomID(t)
	got, err := ParsePeerIDs([]string{a.String() + ", /ip4/127.0.0.1/tcp/1/p2p/" + b.String(), a.String(), ""})
	if err != nil || len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("ParsePeerIDs = %v, %v", got, err)
	}
	if _, err := ParsePeerIDs([]string{"/ip4/127.0.0.1/tcp/1"}); err == nil {
		t.Fatal("multiaddr without a peer id accepted")
	}
	if _, err := ParsePeerIDs([]string{"not-a-peer-id"}); err == nil {
		t.Fatal("bad id accepted")
	}
}

// A non-empty allowlist forces discovery off: Start runs no discv5
// listener (so no UDP port, no ENR), with one INFO line; peer scoring
// still follows the flag. An empty list leaves discovery as main: on
// unless --p2p.no-discovery.
func TestConnectionAllowlistForcesDiscoveryOff(t *testing.T) {
	member := alRandomID(t)
	dir := t.TempDir()
	cfg := &conf.P2PConfig{DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 40}
	s, err := NewService(context.Background(), types.Hash{0x94}, cfg, conf.NodeConfig{DataDir: dir})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop(); _ = s.host.Close() })
	if !s.discoveryEnabled() {
		t.Fatal("no list, discovery flag on: discovery off")
	}
	empty := &Service{cfg: &conf.P2PConfig{}}
	empty.allowlistLog = func(string, ...interface{}) {}
	empty.SetConnectionAllowlist(nil, nil, nil) // empty: as main
	if !empty.discoveryEnabled() {
		t.Fatal("empty list turned discovery off")
	}
	s.SetConnectionAllowlist([]peer.ID{member}, nil, nil)
	if s.discoveryEnabled() {
		t.Fatal("non-empty list left discovery on")
	}
	if !s.peerScoringEnabled() {
		t.Fatal("the list changed peer scoring")
	}
	s.Start()
	if s.dv5Listener != nil || s.ENR() != nil {
		t.Fatal("discv5 listener started (ENR published) with the allowlist on")
	}
	cfg.NoDiscovery = true
	off := &Service{cfg: cfg}
	if off.discoveryEnabled() {
		t.Fatal("--p2p.no-discovery ignored")
	}
}

// At start, with the allowlist on: a list without consensus members is an
// ERROR, and every member that is not a --p2p.peer static peer (so never
// dialled: discovery is off) is named in one ERROR line.
func TestConnectionAllowlistUndialledMembersError(t *testing.T) {
	m0, m1, m2, relay := alRandomID(t), alRandomID(t), alRandomID(t), alRandomID(t)
	var lines alLog
	s := &Service{cfg: &conf.P2PConfig{}, protectedPeers: map[peer.ID]struct{}{m0: {}}}
	s.allowlistLog = lines.log
	s.SetConnectionAllowlist([]peer.ID{m0, m1, m2}, map[peer.ID]string{m0: "validator 0", m1: "validator 1"}, nil)
	if lines.count("no dial address") != 1 || lines.count("validator 1="+m1.String()) != 1 ||
		lines.count("member="+m2.String()) != 1 || lines.count(m0.String()) != 0 {
		t.Fatalf("undialled-member ERROR wrong: %q", lines.all())
	}

	var only alLog
	r := &Service{cfg: &conf.P2PConfig{}, protectedPeers: map[peer.ID]struct{}{}}
	r.allowlistLog = only.log
	r.SetConnectionAllowlist(nil, nil, []peer.ID{relay})
	if only.count("no members listed") != 1 {
		t.Fatalf("relay-only list: %q", only.all())
	}

	var ok alLog
	full := &Service{cfg: &conf.P2PConfig{}, protectedPeers: map[peer.ID]struct{}{m0: {}, m1: {}}}
	full.allowlistLog = ok.log
	full.SetConnectionAllowlist([]peer.ID{m0, m1}, nil, nil)
	if len(ok.all()) != 0 {
		t.Fatalf("every member a static peer, logged %q", ok.all())
	}
}

//go:build !race

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile-1 validator connection allowlist (RULING-flood-phase1-connection-
// allowlist-2026-12-16, point 8) with real consensus messages over real
// libp2p hosts.
//
// LAYER: every node is a real p2p.Service (TCP on 127.0.0.1, the
// production gater, gossipsub, message id and topic names) with its
// allowlist installed by SetConnectionAllowlist, as the node does. On it
// runs a real hotstuff Service (Start: processOutputs, pacemaker,
// subscribeMessages, the Rotor and consensus_msg stream handlers), with
// its member gate set from the same list. Every proposal, vote, QC and
// timeout crosses libp2p: the gossip topic and the direct streams. Only
// block production and import are modelled (alChain): a leader's block
// is announced to every engine as imported, then handed to the leader.
//
// BUILD TAG !race, reason: package-global metrics written by seven
// Services in one process. The hotstuff gauges are package globals
// (metrics.go:186 updateMetricsBlockCommitted, :200
// updateMetricsViewChanged, hotstuff_current_view), and
// the vendored victoria-metrics Counter.Set reads its value without
// atomics (ledgerwatch/victoria-metrics v0.0.4 counter.go:66) before its
// atomic store, so two Services' processOutputs goroutines race there. A
// node runs one Service, so production never has two writers; neither the
// allowlist nor this test's code is in the reports. The allowlist and gate
// code is covered under -race by internal/p2p allowlist_test.go and the
// hotstuff member-gate, refusal-log and stale-member tests. These tests do
// run in the ordinary (non-race) full run. docs/OPEN_ISSUES.md, "Package-
// global hotstuff metrics race with several Services in one process".

package hotstuff

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/params"
)

// alP2P is the hotstuff Service's transport over a real p2p.Service, as
// the node's adapter: publish/subscribe through the p2p service, direct
// streams on its host.
type alP2P struct{ svc *p2p.Service }

func (a alP2P) PublishToTopic(ctx context.Context, topic string, data []byte, opts ...pubsub.PubOpt) error {
	return a.svc.PublishToTopic(ctx, topic, data, opts...)
}
func (a alP2P) SubscribeToTopic(topic string, opts ...pubsub.SubOpt) (*pubsub.Subscription, error) {
	return a.svc.SubscribeToTopic(topic, opts...)
}
func (a alP2P) Encoding() encoder.NetworkEncoding { return &encoder.SszNetworkEncoder{} }
func (a alP2P) SendRawBytes(ctx context.Context, data []byte, topic string, pid peer.ID) error {
	s, err := a.svc.Host().NewStream(ctx, pid, protocol.ID(topic))
	if err != nil {
		return err
	}
	defer s.Close()
	_, err = s.Write(data)
	return err
}
func (a alP2P) SetStreamHandler(topic string, handler func(data []byte, from peer.ID)) {
	a.svc.Host().SetStreamHandler(protocol.ID(topic), func(s network.Stream) {
		defer s.Close()
		data, _ := io.ReadAll(s)
		handler(data, s.Conn().RemotePeer())
	})
}
func (a alP2P) ConnectedPeers() []peer.ID                { return a.svc.Host().Network().Peers() }
func (a alP2P) PubSub() *pubsub.PubSub                   { return a.svc.PubSub() }
func (a alP2P) PeerID() peer.ID                          { return a.svc.Host().ID() }
func (a alP2P) DenyPeerFor(pid peer.ID, d time.Duration) { a.svc.DenyPeerFor(pid, d) }
func (a alP2P) Disconnect(pid peer.ID) error             { return a.svc.Disconnect(pid) }

// alChain models block production and import for the fleet: a leader's
// TriggerBlockProduction makes a block on the parent, every engine is told
// it is imported (EventBlockImported), then the leader gets it as ready. Commits are recorded
// per node.
type alChain struct {
	mu        sync.Mutex
	svcs      []*Service
	seq       uint64
	parent    map[types.Hash]types.Hash
	committed []map[types.Hash]time.Time
	madeAt    map[types.Hash]time.Time
	made      []types.Hash
}

type alNodeChain struct {
	c *alChain
	i int
}

func (nc alNodeChain) TriggerBlockProduction(parent types.Hash) { go nc.c.produce(nc.i, parent) }

func (nc alNodeChain) CommitToCanonical(h types.Hash) error {
	nc.c.mu.Lock()
	defer nc.c.mu.Unlock()
	if _, ok := nc.c.committed[nc.i][h]; !ok {
		nc.c.committed[nc.i][h] = time.Now()
	}
	return nil
}

func (c *alChain) produce(leader int, parent types.Hash) {
	c.mu.Lock()
	c.seq++
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], c.seq)
	h := types.BytesToHash(append(parent.Bytes(), b[:]...))
	h[0] ^= 0xa1
	c.parent[h] = parent
	c.madeAt[h] = time.Now()
	c.made = append(c.made, h)
	svcs := c.svcs
	c.mu.Unlock()
	// The engines are told directly (Service.NotifyBlockImported needs the
	// header in chaindata, which this model has none of).
	for _, s := range svcs {
		if s != nil {
			_ = s.engine.Engine().ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent})
		}
	}
	_ = svcs[leader].engine.Engine().ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h})
}

// commits returns, per node, the number of blocks it committed.
func (c *alChain) commits() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]int, len(c.committed))
	for i, m := range c.committed {
		out[i] = len(m)
	}
	return out
}

// commitLags is, for blocks committed by node i, commit time minus the
// time the block was made.
func (c *alChain) commitLags(i int, from, to time.Time) []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for h, at := range c.committed[i] {
		if made := c.madeAt[h]; !made.Before(from) && made.Before(to) {
			out = append(out, at.Sub(made))
		}
	}
	return out
}

// sameCommits fails the test unless every node in nodes committed only
// blocks that every other one of them committed too, or a prefix of them
// (a node may trail by the last few blocks when the run stops).
func (c *alChain) sameCommits(t *testing.T, nodes []int) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	counts := map[types.Hash]int{}
	for _, i := range nodes {
		for h := range c.committed[i] {
			counts[h]++
		}
	}
	partial := 0
	for _, n := range counts {
		if n != len(nodes) {
			partial++
		}
	}
	if partial > 2 {
		t.Fatalf("%d blocks committed by only some of the nodes", partial)
	}
}

func alSkipShort(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("wall-time fleet on real libp2p; skipped in -short")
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

// alNewP2P builds a real loopback p2p.Service, not started.
func alNewP2P(t *testing.T) *p2p.Service {
	t.Helper()
	dir := t.TempDir()
	cfg := &conf.P2PConfig{DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 40, NoDiscovery: true}
	s, err := p2p.NewService(context.Background(), p1TestIdentity.GenesisHash, cfg, conf.NodeConfig{DataDir: dir})
	if err != nil {
		t.Fatalf("p2p.NewService: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Stop()
		_ = s.Host().Close()
	})
	return s
}

func alConnect(a, b *p2p.Service) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = a.Host().Connect(ctx, peer.AddrInfo{ID: b.Host().ID(), Addrs: b.Host().Addrs()})
}

func alConnected(a, b *p2p.Service) bool {
	return a.Host().Network().Connectedness(b.Host().ID()) == network.Connected
}

// alSettle waits until a and b are connected (want) or not, both ways.
func alSettle(t *testing.T, a, b *p2p.Service, want bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for (alConnected(a, b) != want || alConnected(b, a) != want) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if alConnected(a, b) != want || alConnected(b, a) != want {
		t.Fatalf("%s - %s connected %v, want %v", a.Host().ID(), b.Host().ID(), alConnected(a, b), want)
	}
}

// alFleet is n validators on real hosts with allowlists and member gates,
// running real hotstuff Services.
type alFleet struct {
	setup *testSetup
	p2ps  []*p2p.Service
	svcs  []*Service
	chain *alChain
}

// newAlFleet builds the fleet. listed[i], when set, is the (stale) id the
// others list for validator i. extra are further allowlisted peers (the
// operator's relays). The services are started after every list is in.
//
// h2v4 switches the validators to the chain-bound H2-v4 signing profile,
// so every Decide is also published on the H2-v4 topic (the one Decide
// followers take).
func newAlFleet(t *testing.T, n int, listed map[int]peer.ID, extra func() []peer.ID, h2v4 bool) *alFleet {
	t.Helper()
	f := &alFleet{setup: newTestSetup(t, n), chain: &alChain{parent: map[types.Hash]types.Hash{}, madeAt: map[types.Hash]time.Time{}}}
	ids := make([]peer.ID, n)
	for i := 0; i < n; i++ {
		f.p2ps = append(f.p2ps, alNewP2P(t))
		ids[i] = f.p2ps[i].Host().ID()
		f.chain.committed = append(f.chain.committed, map[types.Hash]time.Time{})
	}
	forkDigest := [4]byte{p1TestIdentity.GenesisHash[0], p1TestIdentity.GenesisHash[1], p1TestIdentity.GenesisHash[2], p1TestIdentity.GenesisHash[3]}
	gossipTopic := fmt.Sprintf(p2p.HotStuffConsensusTopicFormat, forkDigest)
	for i, ps := range f.p2ps {
		members := append([]peer.ID(nil), ids...)
		for j, id := range listed {
			if j != i {
				members[j] = id
			}
		}
		labels := make(map[peer.ID]string, n)
		for j, id := range members {
			labels[id] = fmt.Sprintf("validator %d", j)
		}
		var ex []peer.ID
		if extra != nil {
			ex = extra()
		}
		ps.SetConnectionAllowlist(members, labels, ex)
		ps.Start()

		h := New(&params.HotStuffConfig{BaseTimeout: 1500, MaxTimeout: 6000}, nil)
		h.Authorize(f.setup.validators[i].Address, f.setup.keys[i])
		if err := h.InitEngine(f.setup.validators, f.setup.f); err != nil {
			t.Fatal(err)
		}
		if h2v4 {
			if err := h.EnableH2V4(p1TestIdentity); err != nil {
				t.Fatal(err)
			}
		}
		s := NewService(h, alP2P{ps}, memdb.NewTestDB(t), gossipTopic, p2p.RPCHotStuffDirectTopicV1)
		if h2v4 {
			s.SetH2V4Identity(p1TestIdentity)
		}
		if err := s.ConfigureVoteStore(filepath.Join(t.TempDir(), "hotstuff-votes"), p1TestIdentity.GenesisHash, true); err != nil {
			t.Fatal(err)
		}
		if err := s.SetOperatorVoteFloor(0); err != nil {
			t.Fatal(err)
		}
		s.SetMemberGate(MemberGateConfig{Members: members})
		s.SetBlockProducer(alNodeChain{c: f.chain, i: i})
		f.svcs = append(f.svcs, s)
	}
	f.chain.svcs = f.svcs
	return f
}

// connect dials every pair (and each stranger to every validator, both
// ways) and waits for the expected graph: validators i and j connected
// unless one of them is in cut.
func (f *alFleet) connect(t *testing.T, cut map[int]bool, strangers ...*p2p.Service) {
	t.Helper()
	for i := range f.p2ps {
		for j := i + 1; j < len(f.p2ps); j++ {
			alConnect(f.p2ps[i], f.p2ps[j])
		}
		for _, x := range strangers {
			alConnect(x, f.p2ps[i])
			alConnect(f.p2ps[i], x)
		}
	}
	for i := range f.p2ps {
		for j := i + 1; j < len(f.p2ps); j++ {
			alSettle(t, f.p2ps[i], f.p2ps[j], !cut[i] && !cut[j])
		}
		for _, x := range strangers {
			alSettle(t, f.p2ps[i], x, false)
		}
	}
}

// start starts every hotstuff Service and waits for the consensus topic
// mesh to form.
func (f *alFleet) start(t *testing.T) {
	t.Helper()
	for _, s := range f.svcs {
		if err := s.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		s := s
		t.Cleanup(s.Stop)
	}
	time.Sleep(2 * time.Second) // subscriptions propagate, gossipsub heartbeats graft
}

// run waits d and reports the commits per node and the blocks made.
func (f *alFleet) run(d time.Duration) []int {
	time.Sleep(d)
	return f.chain.commits()
}

// Point 8, item 2: seven validators whose lists name one another commit
// over real libp2p; a stranger dialling every validator connects to none.
func TestAllowlistFleetSevenCommitsRealLibp2p(t *testing.T) {
	alSkipShort(t)
	f := newAlFleet(t, 7, nil, nil, false)
	stranger := alNewP2P(t)
	stranger.Start()
	f.connect(t, nil, stranger)
	f.start(t)
	before := f.chain.commits()
	commits := f.run(8 * time.Second)
	t.Logf("7 validators over real libp2p, 8 s: blocks made %d, commits per node %v (before %v)", len(f.chain.made), commits, before)
	for i, c := range commits {
		if c-before[i] < 5 {
			t.Fatalf("validator %d committed %d blocks in 8 s, want at least 5", i, c-before[i])
		}
	}
	f.chain.sameCommits(t, []int{0, 1, 2, 3, 4, 5, 6})
	for _, ps := range f.p2ps {
		if alConnected(ps, stranger) || alConnected(stranger, ps) {
			t.Fatal("stranger connected to a validator")
		}
	}
}

// Point 8, item 3: validator S restarted with a new peer id; the other six
// still list its old one, so S connects to nobody (the ERROR line naming
// validator S and the stale id: internal/p2p TestConnectionAllowlist
// StaleMemberError). The other six commit over real libp2p; S commits
// nothing.
func TestAllowlistFleetStaleIDSixCommitRealLibp2p(t *testing.T) {
	alSkipShort(t)
	const n, s = 7, 6
	f := newAlFleet(t, n, map[int]peer.ID{s: alRandomID(t)}, nil, false)
	f.connect(t, map[int]bool{s: true})
	f.start(t)
	commits := f.run(12 * time.Second)
	t.Logf("6 of 7 over real libp2p (validator %d unreachable), 12 s: blocks made %d, commits per node %v", s, len(f.chain.made), commits)
	for i, c := range commits {
		if i == s {
			if c != 0 {
				t.Fatalf("the unreachable validator committed %d blocks", c)
			}
			continue
		}
		if c < 5 {
			t.Fatalf("validator %d committed %d blocks in 12 s, want at least 5", i, c)
		}
	}
	f.chain.sameCommits(t, []int{0, 1, 2, 3, 4, 5})
}

// alFollowerChain records a Decide follower's commits.
type alFollowerChain struct {
	mu        sync.Mutex
	committed map[types.Hash]struct{}
}

func (c *alFollowerChain) CommitToCanonical(h types.Hash) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.committed[h] = struct{}{}
	return nil
}

func (c *alFollowerChain) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.committed)
}

// Ruling point 4: a plain follower behind a listed relay. Seven validators
// with allowlists naming one another plus the relay R (--p2p.allow-peers);
// R and the follower F run main's Decide follower (DecideFollower: the
// decode-only H2-v4 topic validator, then gossipsub forwarding, no
// verify-before-forward). F has no allowlist and is on no validator's
// list: its dials to the validators are refused, its only link is R. F
// commits the blocks the validators commit, every one through a Decide
// that crossed R over real libp2p.
func TestAllowlistFleetFollowerBehindRelayRealLibp2p(t *testing.T) {
	alSkipShort(t)
	relay, follower := alNewP2P(t), alNewP2P(t)
	f := newAlFleet(t, 7, nil, func() []peer.ID { return []peer.ID{relay.Host().ID()} }, true)
	relay.Start()
	follower.Start()

	startFollower := func(ps *p2p.Service) *alFollowerChain {
		chain := &alFollowerChain{committed: map[types.Hash]struct{}{}}
		df, err := NewDecideFollower(newFollowerTestEngine(t, f.setup), chain, alP2P{ps}, p1TestIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if err := df.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(df.Stop)
		return chain
	}
	relayChain, followerChain := startFollower(relay), startFollower(follower)

	f.connect(t, nil)
	for _, v := range f.p2ps {
		alConnect(relay, v)
		alSettle(t, relay, v, true)
		alConnect(follower, v)
		alConnect(v, follower)
		alSettle(t, follower, v, false)
	}
	alConnect(follower, relay)
	alSettle(t, follower, relay, true)

	f.start(t)
	commits := f.run(8 * time.Second)
	got := followerChain.count()
	t.Logf("follower behind relay, 8 s: validators committed %v, relay %d, follower %d", commits, relayChain.count(), got)
	if commits[0] < 5 {
		t.Fatalf("validators committed %d blocks, want at least 5", commits[0])
	}
	// The follower may trail by the Decides still in flight when the run stops.
	if got < commits[0]-3 {
		t.Fatalf("follower committed %d of the validators' %d blocks", got, commits[0])
	}
	f.chain.mu.Lock()
	followerChain.mu.Lock()
	for h := range followerChain.committed {
		if _, ok := f.chain.committed[0][h]; !ok {
			t.Errorf("follower committed %s, which validator 0 did not", h.Hex()[:12])
		}
	}
	followerChain.mu.Unlock()
	f.chain.mu.Unlock()
	for _, v := range f.p2ps {
		if alConnected(follower, v) || alConnected(v, follower) {
			t.Fatal("follower connected to a validator")
		}
	}
}

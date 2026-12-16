// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile-1 validator connection allowlist (RULING-flood-phase1-connection-
// allowlist-2026-12-16, point 8) on real libp2p hosts.
//
// LAYER: every validator, relay, follower and attacker is a real
// p2p.Service (TCP on 127.0.0.1, the production gater, gossipsub and
// message id); each validator's allowlist is installed with
// SetConnectionAllowlist, as the node does. Who can talk to whom is what
// those hosts actually connect: the liveness harness (zz_liveness_harness_
// test.go) runs the consensus over ltNet.links read live from the hosts'
// connectedness, and its member M is a real Service. The H2-v4 Decides the
// validators broadcast are published on the real Decide topic from the
// sending validator's host; the relay and the follower run the real
// DecideFollower on theirs.
//
// The ERROR line half of the stale-id item is asserted in
// internal/p2p/allowlist_test.go (TestConnectionAllowlistStaleMemberError):
// the line comes after 60 s, which this package cannot shorten.

package hotstuff

import (
	"context"
	"crypto/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal/p2p"
)

// alService builds a real loopback p2p.Service; prepare runs before Start.
func alService(t *testing.T, prepare func(s *p2p.Service)) *p2p.Service {
	t.Helper()
	dir := t.TempDir()
	cfg := &conf.P2PConfig{DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 40, NoDiscovery: true}
	s, err := p2p.NewService(context.Background(), p1TestIdentity.GenesisHash, cfg, conf.NodeConfig{DataDir: dir})
	if err != nil {
		t.Fatalf("p2p.NewService: %v", err)
	}
	if prepare != nil {
		prepare(s)
	}
	s.Start()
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

// alValidators builds n validator hosts whose allowlists name every
// validator (listed[i] overrides the id the others list for validator i:
// a stale id) plus extra.
func alValidators(t *testing.T, n int, listed map[int]peer.ID, extra func() []peer.ID) []*p2p.Service {
	t.Helper()
	ids := make([]peer.ID, n)
	pending := make([]*p2p.Service, n)
	for i := range pending {
		dir := t.TempDir()
		cfg := &conf.P2PConfig{DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 40, NoDiscovery: true}
		s, err := p2p.NewService(context.Background(), p1TestIdentity.GenesisHash, cfg, conf.NodeConfig{DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Stop(); _ = s.Host().Close() })
		pending[i], ids[i] = s, s.Host().ID()
	}
	for i, s := range pending {
		members := append([]peer.ID(nil), ids...)
		for j, id := range listed {
			if j != i {
				members[j] = id
			}
		}
		var ex []peer.ID
		if extra != nil {
			ex = extra()
		}
		s.SetConnectionAllowlist(members, ex)
		s.Start()
	}
	return pending
}

// alMeshLinks connects every pair (and the strangers to every validator)
// and returns the live connection graph of the validators.
func alMeshLinks(t *testing.T, vals []*p2p.Service, strangers ...*p2p.Service) func(i, j int) bool {
	t.Helper()
	for i := range vals {
		for j := i + 1; j < len(vals); j++ {
			alConnect(vals[i], vals[j])
		}
		for _, x := range strangers {
			alConnect(x, vals[i])
			alConnect(vals[i], x)
		}
	}
	for i := range vals {
		for _, x := range strangers {
			alSettle(t, vals[i], x, false)
		}
	}
	return func(i, j int) bool { return i != j && alConnected(vals[i], vals[j]) }
}

// Point 8, item 2: a seven-member fleet whose validators carry lists of
// one another commits, a stranger dialling every validator connects to
// none, and every vote or timeout for a validator reaches it.
func TestAllowlistFleetSevenCommits(t *testing.T) {
	ltSkipShort(t)
	vals := alValidators(t, 7, nil, nil)
	stranger := alService(t, nil)
	links := alMeshLinks(t, vals, stranger)
	for i := range vals {
		for j := i + 1; j < len(vals); j++ {
			alSettle(t, vals[i], vals[j], true)
		}
	}
	ltMeshRun(t, links)
}

// Point 8, item 3: validator S restarted with a new peer id; the other six
// still list its old one, so S connects to nobody (each of the six logs the
// ERROR line for the stale id, internal/p2p TestConnectionAllowlist
// StaleMemberError). The other six commit: the network grows, M follows,
// and only views S leads time out.
func TestAllowlistFleetStaleIDSixCommit(t *testing.T) {
	ltSkipShort(t)
	const n = 7
	s := (ltMemberIx + 3) % n
	vals := alValidators(t, n, map[int]peer.ID{s: alRandomID(t)}, nil)
	links := alMeshLinks(t, vals)
	for i := range vals {
		for j := i + 1; j < n; j++ {
			alSettle(t, vals[i], vals[j], i != s && j != s)
		}
	}
	net := newLTNetP1(t, n, ltMemberIx)
	net.links = links
	net.excluded = func(i int) bool { return i == s }
	sLed := 0
	t0 := time.Now()
	blocks := net.run(6*time.Second, ltGap, nil)
	for v := ViewNumber(1); v <= net.honestView(); v++ {
		if net.leaderFor(v) == s {
			sLed++
		}
	}
	canon, _ := net.chain.heads()
	timeouts := net.timeoutsBetween(t0, time.Now())
	t.Logf("6 of 7 (S=%d unreachable): %d blocks in 6 s, timed-out views %d (S led %d), network height %d, M canonical %d",
		s, len(blocks), timeouts, sLed, net.honestHeight(), canon)
	if len(blocks) < 8 {
		t.Fatalf("%d blocks in 6 s, want the six to keep committing", len(blocks))
	}
	if timeouts > sLed {
		t.Fatalf("%d views timed out, only the %d S led may", timeouts, sLed)
	}
	if net.honestHeight() < uint64(len(blocks))-2 || net.honestHeight()-canon > 2 {
		t.Fatalf("network height %d for %d blocks, M canonical %d", net.honestHeight(), len(blocks), canon)
	}
}

// alRelayFleet is four validators with lists (each other and the relay), a
// relay without a list running the Decide follower, and a follower behind
// the relay, its dials to the validators refused.
type alRelayFleet struct {
	net      *ltNet
	vals     []*p2p.Service
	relay    *p2p.Service
	follower *p2p.Service
	fchain   *followerChain
	rchain   *followerChain
	pubErrs  atomic.Int64
}

func newAlRelayFleet(t *testing.T) *alRelayFleet {
	t.Helper()
	f := &alRelayFleet{fchain: &followerChain{missing: map[types.Hash]bool{}}, rchain: &followerChain{missing: map[types.Hash]bool{}}}
	f.relay = alService(t, nil)
	f.follower = alService(t, nil)
	f.vals = alValidators(t, 4, nil, func() []peer.ID { return []peer.ID{f.relay.Host().ID()} })
	links := alMeshLinks(t, f.vals, f.follower)
	for _, v := range f.vals {
		alConnect(f.relay, v)
		alSettle(t, f.relay, v, true)
	}
	alConnect(f.follower, f.relay)
	alSettle(t, f.follower, f.relay, true)
	f.net = newLTNetP1(t, 4, ltMemberIx)
	f.net.links = links
	for _, side := range []struct {
		s     *p2p.Service
		chain *followerChain
	}{{f.relay, f.rchain}, {f.follower, f.fchain}} {
		df, err := NewDecideFollower(newFollowerTestEngine(t, f.net.setup), side.chain, side.s, p1TestIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if err := df.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(df.Stop)
	}
	for _, v := range f.vals {
		if _, err := v.JoinTopic(h2V4GossipTopic); err != nil {
			t.Fatal(err)
		}
	}
	// Each validator publishes the Decides it broadcasts from its own host,
	// as Service.publishH2V4Decide does.
	f.net.onBroadcast = func(i int, msg ConsensusMsg) {
		if msg.Type != MsgDecide {
			return
		}
		m := msg
		data, err := EncodeH2V4Gossip(H2V4Envelope{Identity: p1TestIdentity, Message: &m})
		if err != nil {
			f.pubErrs.Add(1)
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := f.vals[i].PublishToTopic(ctx, h2V4GossipTopic, data); err != nil {
				f.pubErrs.Add(1)
			}
		}()
	}
	// The relay and the follower see the validators' subscriptions.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ok := len(f.relay.PubSub().ListPeers(h2V4GossipTopic)) >= 1 && len(f.follower.PubSub().ListPeers(h2V4GossipTopic)) == 1
		if ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return f
}

func (f *alRelayFleet) followerHas(h types.Hash) bool {
	f.fchain.mu.Lock()
	defer f.fchain.mu.Unlock()
	for _, c := range f.fchain.committed {
		if c == h {
			return true
		}
	}
	return false
}

func (f *alRelayFleet) followerCommits() int {
	f.fchain.mu.Lock()
	defer f.fchain.mu.Unlock()
	return len(f.fchain.committed)
}

// alNeverReachedValidators fails if the follower (or x) connected to a
// validator.
func (f *alRelayFleet) checkIsolated(t *testing.T, others ...*p2p.Service) {
	t.Helper()
	for _, v := range f.vals {
		for _, x := range append([]*p2p.Service{f.follower}, others...) {
			if alConnected(v, x) || alConnected(x, v) {
				t.Fatalf("%s connected to validator %s", x.Host().ID(), v.Host().ID())
			}
		}
	}
}

// Point 8, item 4: a follower whose only connection is the operator's relay
// (its dials to the validators are refused) follows the chain: it commits
// what the validators commit, through the relay.
func TestAllowlistFollowerBehindRelay(t *testing.T) {
	ltSkipShort(t)
	f := newAlRelayFleet(t)
	f.checkIsolated(t)
	blocks := f.net.run(5*time.Second, ltGap, nil)
	// The last few Decides may still be on the way.
	deadline := time.Now().Add(5 * time.Second)
	last := blocks[len(blocks)-3].hash
	for !f.followerHas(last) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("follower behind the relay: %d blocks made, follower committed %d, network height %d, publish errors %d",
		len(blocks), f.followerCommits(), f.net.honestHeight(), f.pubErrs.Load())
	if len(blocks) < 10 {
		t.Fatalf("%d blocks in 5 s", len(blocks))
	}
	if !f.followerHas(last) || f.followerCommits() < len(blocks)-3 {
		t.Fatalf("follower committed %d of %d blocks, last-but-two %v", f.followerCommits(), len(blocks), f.followerHas(last))
	}
	f.checkIsolated(t)
}

// alForgedDecides returns count distinct H2-v4 Decides (each its own
// pubsub id) whose CommitQC is a well-formed aggregate by keys outside the
// validator set: the relay decodes each and runs the BLS check, which
// fails.
func alForgedDecides(t *testing.T, count int) [][]byte {
	t.Helper()
	other := newTestSetup(t, 4)
	var sigs []blscommon.Signature
	for i := 0; i < 3; i++ {
		sigs = append(sigs, other.keys[i].Sign([]byte("forged")))
	}
	agg := bls.AggregateSignatures(sigs).Marshal()
	out := make([][]byte, count)
	for i := range out {
		h := types.Hash{0xf0, byte(i >> 16), byte(i >> 8), byte(i)}
		v := ViewNumber(1000 + i)
		qc := QuorumCertificate{View: v, BlockHash: h, AggregateSignature: agg, Signers: []bool{true, true, true, false}}
		data, err := EncodeH2V4Gossip(H2V4Envelope{
			Identity: p1TestIdentity,
			Message:  &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: v, BlockHash: h, CommitQC: qc}},
		})
		if err != nil {
			t.Fatal(err)
		}
		out[i] = data
	}
	return out
}

// Point 8, item 5: an attacker connected to the relay (its dials to the
// validators are refused) floods it with 5000 forged Decides per second.
// The validators' commit times do not change: M's commit lag stays within
// one view gap (ltGap) of its baseline, no view times out, and the network
// keeps its block rate within one block of the baseline's; the attacker
// never connects to a validator.
//
// Bound: the flood phase may be at most one view gap (250 ms) slower at
// its worst than the baseline's worst. The validators receive nothing of
// the flood (no connection); what is left is the shared CPU of this one
// test process, and one view gap is the margin the earlier solo bounds
// used for that.
func TestAllowlistRelayFloodValidatorCommits(t *testing.T) {
	ltSkipShort(t)
	f := newAlRelayFleet(t)
	attacker := alService(t, nil)
	for _, v := range f.vals {
		alConnect(attacker, v)
		alConnect(v, attacker)
	}
	for _, v := range f.vals {
		alSettle(t, v, attacker, false)
	}
	alConnect(attacker, f.relay)
	alSettle(t, attacker, f.relay, true)
	atopic, err := attacker.JoinTopic(h2V4GossipTopic)
	if err != nil {
		t.Fatal(err)
	}
	const rate, floodFor = 5000, 10 * time.Second
	forged := alForgedDecides(t, rate*int(floodFor/time.Second)+rate)

	t0 := time.Now()
	base := f.net.run(5*time.Second, ltGap, nil)
	t1 := time.Now()
	baseMed, baseMax, _ := f.net.memberCommitLag(t0, t1)
	baseTO := f.net.timeoutsBetween(t0, t1)

	var sent atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		ctx := context.Background()
		for i := 0; ; {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			for k := 0; k < rate/1000 && i < len(forged); k++ {
				_ = atopic.Publish(ctx, forged[i])
				i++
				sent.Add(1)
			}
		}
	}()
	commitsBefore := f.followerCommits()
	checksBefore := mxGossipVerifies.Get()
	flood := f.net.run(floodFor, ltGap, nil)
	close(stop)
	wg.Wait()
	t2 := time.Now()
	floodMed, floodMax, _ := f.net.memberCommitLag(t1, t2)
	floodTO := f.net.timeoutsBetween(t1, t2)
	checks := mxGossipVerifies.Get() - checksBefore
	t.Logf("baseline 5 s: %d blocks, M commit lag median %v max %v, timed-out views %d", len(base),
		baseMed.Round(time.Millisecond), baseMax.Round(time.Millisecond), baseTO)
	t.Logf("relay flood %v: %d forged Decides sent (%.0f/s), %d blocks, M commit lag median %v max %v, timed-out views %d; follower committed %d during the flood; Decide BLS checks at the relay and the follower %d",
		floodFor, sent.Load(), float64(sent.Load())/t2.Sub(t1).Seconds(), len(flood), floodMed.Round(time.Millisecond),
		floodMax.Round(time.Millisecond), floodTO, f.followerCommits()-commitsBefore, checks)
	if got := float64(sent.Load()) / t2.Sub(t1).Seconds(); got < 0.8*rate {
		t.Fatalf("flood ran at %.0f msg/s, want about %d", got, rate)
	}
	// The flood reached the relay's verify path (at least half the forged
	// Decides were BLS-checked there), so the relay carried it rather than
	// pubsub dropping or graylisting the attacker early.
	if checks < uint64(sent.Load())/2 {
		t.Fatalf("%d Decide checks for %d forged Decides: the flood did not reach the relay's verify path", checks, sent.Load())
	}
	if floodTO != 0 || baseTO != 0 {
		t.Errorf("timed-out views: baseline %d, flood %d; want 0", baseTO, floodTO)
	}
	if floodMax > baseMax+ltGap {
		t.Errorf("M commit lag max %v during the flood, baseline %v: more than one view gap slower", floodMax, baseMax)
	}
	// Blocks per second within one block of the baseline's.
	baseRate := float64(len(base)) / t1.Sub(t0).Seconds()
	floodRate := float64(len(flood)) / t2.Sub(t1).Seconds()
	if floodRate < baseRate-1 {
		t.Errorf("%.1f blocks/s during the flood, %.1f before", floodRate, baseRate)
	}
	f.checkIsolated(t, attacker)
}

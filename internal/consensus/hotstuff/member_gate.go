// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Consensus member gate (gossip-flood fix, phase 1).
//
// The member set is the operator-supplied list of consensus member peer ids
// (--consensus.member-peers), never an IP and never what a peer relays. When
// the set is empty the gate is off and every check below admits everything,
// as before.
//
// Gossip (the consensus topic and the H2-v4 Decide topic) is not gated by
// membership or rate: it is verified before it is forwarded, whoever relayed
// it (gossip_verify.go). The member set there only decides who may be cut
// off for failed verifications: a non-member past its failure budget is
// disconnected and denied, a member is only counted.
//
// The point-to-point streams -- /hotstuff_direct (Rotor) and the AM42
// consensus_msg stream -- have no shared dedup cache, so they keep the gate:
// every input is judged by its transport peer BEFORE it is decoded.
//
//   - A non-member's input is ignored (dropped / answered 0). Non-members
//     still receive: nothing on the publish or forward side changes.
//   - Every peer's /hotstuff_direct input is counted in a per-peer token
//     bucket; over budget the input is ignored. A non-member that stays
//     over its bucket for nonMemberStreak is disconnected and denied for
//     the configured deny period; a member is disconnected only when it
//     stays far over its budget (memberFarOverFactor times) for
//     memberStreak, and is never denied, so a burst never costs a member
//     its connection. A stream carries only what its sender sends itself,
//     so this budget never charges a relay for others' traffic.
//
// Nothing on the wire changes: topics, protocols, encodings and pubsub
// parameters are the same, and every refusal is an Ignore.

package hotstuff

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/n42blockchain/N42/log"
)

// Defaults for the member gate's direct-stream budget. The honest consensus
// rate is about 3n+3 messages per view (one proposal, n Round-1 votes, a
// PrepareQC, n commit votes, a Decide, and n timeouts in a bad view). At
// n = 7 and 10 views/s (the fastest qs cadence) that is ~240 msg/s over all
// senders; at chain-94 pacing it is ~25 msg/s. One peer's direct input is a
// fraction of it; the default is four times the whole, the burst four
// seconds of it.
const (
	DefaultMemberGatePeerRate  = 1024.0
	DefaultMemberGatePeerBurst = 4096.0
	// DefaultMemberGateDeny is how long a disconnected non-member is refused.
	DefaultMemberGateDeny = 2 * time.Minute
)

const (
	// nonMemberStreak: a non-member refused by its bucket continuously for
	// this long is disconnected.
	nonMemberStreak = time.Second
	// memberStreak and memberFarOverFactor: a member is disconnected only
	// after this long continuously over budget, offering at least this
	// many times its rate.
	memberStreak        = 10 * time.Second
	memberFarOverFactor = 4.0
	// streakGap: refusals further apart than this end a streak.
	streakGap = 250 * time.Millisecond
	// gatePeerTableMax bounds the per-peer table; above it, entries idle
	// for gatePeerIdle are pruned.
	gatePeerTableMax = 4096
	gatePeerIdle     = time.Minute
)

// MemberGateConfig configures the consensus member gate. A zero rate, burst
// or deny period takes its default.
type MemberGateConfig struct {
	Members   []peer.ID
	PeerRate  float64
	PeerBurst float64
	Deny      time.Duration
}

// ParseMemberPeers parses the operator's member list: each entry is a bare
// peer id or a multiaddr ending in /p2p/<id>. An entry naming no peer id is
// an error: membership is by peer id only, so an address alone would admit
// nobody and silently cut that member off.
func ParseMemberPeers(entries []string) ([]peer.ID, error) {
	var out []peer.ID
	seen := make(map[peer.ID]struct{})
	for _, raw := range entries {
		for _, e := range strings.Split(raw, ",") {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			var id peer.ID
			if strings.HasPrefix(e, "/") {
				addr, err := ma.NewMultiaddr(e)
				if err != nil {
					return nil, fmt.Errorf("consensus member %q: %w", e, err)
				}
				ai, err := peer.AddrInfoFromP2pAddr(addr)
				if err != nil {
					return nil, fmt.Errorf("consensus member %q names no peer id: %w", e, err)
				}
				id = ai.ID
			} else {
				d, err := peer.Decode(e)
				if err != nil {
					return nil, fmt.Errorf("consensus member %q: %w", e, err)
				}
				id = d
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, nil
}

// gateVerdict is the gate's answer for one inbound consensus input.
type gateVerdict uint8

const (
	gateAdmit      gateVerdict = iota
	gateNonMember              // ignore: not a member
	gateOverBudget             // ignore: the peer is over its bucket
)

// tokenBucket is a plain token bucket; the caller holds the lock.
type tokenBucket struct {
	tokens float64
	last   time.Time
}

func (b *tokenBucket) take(now time.Time, rate, burst float64) bool {
	if b.last.IsZero() {
		b.tokens = burst
	} else if dt := now.Sub(b.last).Seconds(); dt > 0 {
		b.tokens += dt * rate
		if b.tokens > burst {
			b.tokens = burst
		}
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

type gatePeer struct {
	bucket        tokenBucket
	fail          tokenBucket // gossip verification failures
	cutUntil      time.Time   // cut off for failed verifications until
	streakStart   time.Time
	lastRefused   time.Time
	streakRefused float64
}

// peerDisconnector closes every connection to a peer (p2p.Service.Disconnect).
type peerDisconnector interface {
	Disconnect(peer.ID) error
}

// peerDenier refuses a peer's connections for a while (p2p.Service.DenyPeerFor).
type peerDenier interface {
	DenyPeerFor(pid peer.ID, d time.Duration)
}

// memberGate is the gate state. The member set is fixed at construction and
// read without a lock.
type memberGate struct {
	members map[peer.ID]struct{}
	self    peer.ID
	cfg     MemberGateConfig

	mu    sync.Mutex
	peers map[peer.ID]*gatePeer

	// disconnect is called (on its own goroutine) for a peer to cut off;
	// deny is the deny period, zero for a member.
	disconnect func(pid peer.ID, deny time.Duration)

	nonMemberIgnored atomic.Uint64
	overBudget       atomic.Uint64
	disconnects      atomic.Uint64
	failures         atomic.Uint64 // gossip verification failures
	failureCuts      atomic.Uint64 // non-members cut for them
}

// newMemberGate returns the gate for cfg, or nil when cfg names no member
// (gate off). self is this node's peer id, always admitted.
func newMemberGate(cfg MemberGateConfig, self peer.ID) *memberGate {
	if len(cfg.Members) == 0 {
		return nil
	}
	if cfg.PeerRate <= 0 {
		cfg.PeerRate = DefaultMemberGatePeerRate
	}
	if cfg.PeerBurst <= 0 {
		cfg.PeerBurst = DefaultMemberGatePeerBurst
	}
	if cfg.Deny <= 0 {
		cfg.Deny = DefaultMemberGateDeny
	}
	g := &memberGate{
		members: make(map[peer.ID]struct{}, len(cfg.Members)),
		self:    self,
		cfg:     cfg,
		peers:   make(map[peer.ID]*gatePeer),
	}
	for _, id := range cfg.Members {
		g.members[id] = struct{}{}
	}
	return g
}

// enabled reports whether the gate is on (a nil gate is off).
func (g *memberGate) enabled() bool { return g != nil }

// memberCount is the configured member count (0 when off).
func (g *memberGate) memberCount() int {
	if g == nil {
		return 0
	}
	return len(g.members)
}

func (g *memberGate) isMember(pid peer.ID) bool {
	if g == nil {
		return true
	}
	if pid == g.self && pid != "" {
		return true
	}
	_, ok := g.members[pid]
	return ok
}

// admitMember is the membership check alone (the AM42 stream, which has its
// own per-(peer, kind, view) limiter): true when the gate is off, for this
// node itself, and for a member.
func (g *memberGate) admitMember(from peer.ID) bool {
	if g.isMember(from) {
		return true
	}
	g.nonMemberIgnored.Add(1)
	mxGateNonMemberIgnored.Inc()
	return false
}

// admit judges one gossip or /hotstuff_direct input from its transport peer
// before anything is decoded: membership, then the peer's bucket. Over a
// sustained streak it cuts the peer off (see the file comment).
func (g *memberGate) admit(from peer.ID, now time.Time) gateVerdict {
	if g == nil || (from == g.self && from != "") {
		return gateAdmit
	}
	member := g.isMember(from)
	var cut bool
	g.mu.Lock()
	p := g.peerLocked(from, now)
	ok := p.bucket.take(now, g.cfg.PeerRate, g.cfg.PeerBurst)
	if !ok {
		if p.streakStart.IsZero() || now.Sub(p.lastRefused) > streakGap {
			p.streakStart, p.streakRefused = now, 0
		}
		p.lastRefused = now
		p.streakRefused++
		dur := now.Sub(p.streakStart)
		if member {
			// Refused at least (factor - 1) x rate per second: offered at
			// least factor x the budget for the whole streak.
			cut = dur >= memberStreak && p.streakRefused >= (memberFarOverFactor-1)*g.cfg.PeerRate*dur.Seconds()
		} else {
			cut = dur >= nonMemberStreak
		}
		if cut {
			p.streakStart, p.streakRefused = time.Time{}, 0
		}
	}
	g.mu.Unlock()
	if cut {
		g.cut(from, member, "over its rate budget")
	}
	switch {
	case !member:
		g.nonMemberIgnored.Add(1)
		mxGateNonMemberIgnored.Inc()
		return gateNonMember
	case !ok:
		g.overBudget.Add(1)
		mxGateOverBudget.Inc()
		return gateOverBudget
	}
	return gateAdmit
}

// peerLocked returns pid's entry, creating it. Caller holds g.mu.
func (g *memberGate) peerLocked(pid peer.ID, now time.Time) *gatePeer {
	p := g.peers[pid]
	if p == nil {
		if len(g.peers) >= gatePeerTableMax {
			g.pruneLocked(now)
		}
		p = &gatePeer{}
		g.peers[pid] = p
	}
	return p
}

// noteGossipFailure counts one failed gossip verification (or an
// undecodable / out-of-range message) against the delivering peer. A
// non-member past its failure budget is cut off (disconnected and denied)
// and true is returned; a member, and this node, are only counted.
func (g *memberGate) noteGossipFailure(from peer.ID, now time.Time) bool {
	if g == nil {
		return false
	}
	g.failures.Add(1)
	if g.isMember(from) {
		return false
	}
	g.mu.Lock()
	p := g.peerLocked(from, now)
	cut := !p.fail.take(now, gossipFailRate, gossipFailBurst) && !now.Before(p.cutUntil)
	if cut {
		p.cutUntil = now.Add(g.cfg.Deny)
	}
	g.mu.Unlock()
	if cut {
		g.failureCuts.Add(1)
		mxGossipFailureCuts.Inc()
		g.cut(from, false, "past its gossip verification failure budget")
	}
	return cut
}

// cutNonMember cuts a non-member off below pubsub (denied and disconnected)
// unless it already is, and reports whether pid is a cut-off non-member.
// A member, this node and a nil gate are never cut: false.
func (g *memberGate) cutNonMember(pid peer.ID, now time.Time, why string) bool {
	if g == nil || g.isMember(pid) {
		return false
	}
	g.mu.Lock()
	p := g.peerLocked(pid, now)
	fresh := !now.Before(p.cutUntil)
	if fresh {
		p.cutUntil = now.Add(g.cfg.Deny)
	}
	g.mu.Unlock()
	if fresh {
		g.cut(pid, false, why)
	}
	return true
}

// isCut reports whether from was cut off and its deny period has not
// passed.
func (g *memberGate) isCut(from peer.ID, now time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.peers[from]
	return p != nil && now.Before(p.cutUntil)
}

func (g *memberGate) cut(pid peer.ID, member bool, why string) {
	g.disconnects.Add(1)
	mxGateDisconnects.Inc()
	deny := g.cfg.Deny
	if member {
		deny = 0
	}
	log.Warn("hotstuff: consensus peer "+why+", disconnecting",
		"peer", pid, "member", member, "deny", deny)
	if g.disconnect != nil {
		go g.disconnect(pid, deny)
	}
}

// pruneLocked drops entries idle for gatePeerIdle, keeping peers still cut
// off. Caller holds g.mu.
func (g *memberGate) pruneLocked(now time.Time) {
	for id, p := range g.peers {
		last := p.bucket.last
		if p.fail.last.After(last) {
			last = p.fail.last
		}
		if now.Sub(last) >= gatePeerIdle && !now.Before(p.cutUntil) {
			delete(g.peers, id)
		}
	}
}

// memberGateUngatedMsg is the start-up error when a profile-1 node runs with
// no member list.
const memberGateUngatedMsg = "consensus input accepted from any peer; R7 must hold"

// memberGateErrorLog is the logger for memberGateUngatedMsg (tests swap it).
var memberGateErrorLog = log.Error

// reportMemberGate sets the gate gauges and, on a profile-1 chain with the
// gate off, logs memberGateUngatedMsg once at start. It never refuses the
// start: the frozen launcher passes no list.
func reportMemberGate(g *memberGate, profile1 bool) {
	if g.enabled() {
		mxGateEnabled.Set(1)
	} else {
		mxGateEnabled.Set(0)
	}
	mxGateMembers.Set(uint64(g.memberCount()))
	if !g.enabled() && profile1 {
		memberGateErrorLog(memberGateUngatedMsg,
			"flag", "--consensus.member-peers", "members", 0)
		return
	}
	if g.enabled() {
		log.Info("hotstuff: consensus member gate on", "members", g.memberCount(),
			"peerRate", g.cfg.PeerRate, "peerBurst", g.cfg.PeerBurst, "deny", g.cfg.Deny)
	}
}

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
// With the gate on, every consensus input is judged by its transport peer
// (pubsub's propagation source, the stream's remote peer) BEFORE it is
// decoded, on all three entry points: the consensus gossip topic validator,
// the /hotstuff_direct (Rotor) stream and the AM42 consensus_msg stream.
//
//   - A non-member's input is ignored (gossip: ValidationIgnore, never
//     Reject; streams: dropped / answered 0). Non-members still receive:
//     nothing on the publish or forward side changes.
//   - Every peer's gossip and /hotstuff_direct input is counted in a
//     per-peer token bucket; over budget the input is ignored. A non-member
//     that stays over its bucket for nonMemberStreak is disconnected and
//     denied for the configured deny period; a member is disconnected only
//     when it stays far over its budget (memberFarOverFactor times) for
//     memberStreak, and is never denied, so a burst never costs a member
//     its connection.
//   - A relay budget bounds what this node accepts for forwarding: a global
//     bucket, and within it a share per delivering peer (half the global),
//     so one peer cannot use all of it. Over it a relayed message is still
//     handed to the engine, but reported Ignore so pubsub does not forward
//     it. Own publishes never pass through a budget, so relayed traffic
//     cannot crowd them out of the per-peer outbound queues.
//
// Pubsub runs StrictNoSign / WithNoAuthor: a message names no author, so
// the only identity a budget can be charged to is the delivering peer
// (ReceivedFrom), which for relayed traffic is the relay, not the
// publisher. The relay budget is therefore kept at or below half the
// per-peer budget (enforced): whatever an honest member forwards, its own
// messages included, stays inside the budget its neighbours give it, so a
// Byzantine member flooding through an honest relay can never push that
// relay over budget, let alone get it disconnected (4x for 10 s).
//
// Nothing on the wire changes: topics, protocols, encodings and pubsub
// parameters are the same, and every refusal is Ignore.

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

// Defaults for the member gate's budgets. The honest consensus rate is about
// 3n+3 messages per view (one proposal, n Round-1 votes, a PrepareQC, n
// commit votes, a Decide, and n timeouts in a bad view); a member in a full
// mesh relays all of it. At n = 7 and 10 views/s (the fastest qs cadence)
// that is ~240 msg/s; at chain-94 pacing it is ~25 msg/s. The relay default
// is twice the fastest case and twenty times the chain-94 case; the
// per-peer default is twice the relay budget (see the file comment); each
// burst holds four seconds.
const (
	DefaultMemberGatePeerRate  = 1024.0
	DefaultMemberGatePeerBurst = 4096.0
	// The relay budget covers every peer together; one delivering peer may
	// use at most relaySourceShare of it.
	DefaultMemberGateRelayRate  = 512.0
	DefaultMemberGateRelayBurst = 2048.0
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
	// relaySourceShare: the fraction of the relay budget one delivering
	// peer may use.
	relaySourceShare = 0.5
	// relayPeerRatio: the relay budget is at most this fraction of the
	// per-peer budget.
	relayPeerRatio = 0.5
)

// MemberGateConfig configures the consensus member gate. A zero rate, burst
// or deny period takes its default.
type MemberGateConfig struct {
	Members    []peer.ID
	PeerRate   float64
	PeerBurst  float64
	RelayRate  float64
	RelayBurst float64
	Deny       time.Duration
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
	relay         tokenBucket // this peer's share of the relay budget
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
	relay tokenBucket

	// disconnect is called (on its own goroutine) for a peer to cut off;
	// deny is the deny period, zero for a member.
	disconnect func(pid peer.ID, deny time.Duration)

	nonMemberIgnored atomic.Uint64
	overBudget       atomic.Uint64
	disconnects      atomic.Uint64
	relayLocalOnly   atomic.Uint64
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
	if cfg.RelayRate <= 0 {
		cfg.RelayRate = DefaultMemberGateRelayRate
	}
	if cfg.RelayBurst <= 0 {
		cfg.RelayBurst = DefaultMemberGateRelayBurst
	}
	if cfg.Deny <= 0 {
		cfg.Deny = DefaultMemberGateDeny
	}
	// Keep the relay budget inside the budget our neighbours give us.
	if limit := cfg.PeerRate * relayPeerRatio; cfg.RelayRate > limit {
		log.Warn("hotstuff: member gate relay rate above half the per-peer rate, lowered",
			"relayRate", cfg.RelayRate, "peerRate", cfg.PeerRate, "now", limit)
		cfg.RelayRate = limit
	}
	if limit := cfg.PeerBurst * relayPeerRatio; cfg.RelayBurst > limit {
		log.Warn("hotstuff: member gate relay burst above half the per-peer burst, lowered",
			"relayBurst", cfg.RelayBurst, "peerBurst", cfg.PeerBurst, "now", limit)
		cfg.RelayBurst = limit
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
	p := g.peers[from]
	if p == nil {
		if len(g.peers) >= gatePeerTableMax {
			g.pruneLocked(now)
		}
		p = &gatePeer{}
		g.peers[from] = p
	}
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
		g.cut(from, member)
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

// allowRelay takes one token from from's share of the relay budget and one
// from the global relay budget (true when the gate is off).
func (g *memberGate) allowRelay(from peer.ID, now time.Time) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	ok := true
	if p := g.peers[from]; p != nil {
		ok = p.relay.take(now, g.cfg.RelayRate*relaySourceShare, max(1, g.cfg.RelayBurst*relaySourceShare))
	}
	if ok {
		ok = g.relay.take(now, g.cfg.RelayRate, g.cfg.RelayBurst)
	}
	g.mu.Unlock()
	if !ok {
		g.relayLocalOnly.Add(1)
		mxGateRelayLocalOnly.Inc()
	}
	return ok
}

func (g *memberGate) cut(pid peer.ID, member bool) {
	g.disconnects.Add(1)
	mxGateDisconnects.Inc()
	deny := g.cfg.Deny
	if member {
		deny = 0
	}
	log.Warn("hotstuff: consensus peer over its rate budget, disconnecting",
		"peer", pid, "member", member, "deny", deny)
	if g.disconnect != nil {
		go g.disconnect(pid, deny)
	}
}

// pruneLocked drops entries idle for gatePeerIdle. Caller holds g.mu.
func (g *memberGate) pruneLocked(now time.Time) {
	for id, p := range g.peers {
		if now.Sub(p.bucket.last) >= gatePeerIdle {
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
			"peerRate", g.cfg.PeerRate, "peerBurst", g.cfg.PeerBurst,
			"relayRate", g.cfg.RelayRate, "relayBurst", g.cfg.RelayBurst, "deny", g.cfg.Deny)
	}
}

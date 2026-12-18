// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The consensus gossip guard (verify before forward) of
// docs/design/consensus-gossip-verify-before-forward.md, sections 7, 10 and
// 12, as ruled in RULING-flood-phase2-verify-before-forward-2026-12-18.
// Off unless P2PConfig.ConsensusGossipGuard is set
// (--p2p.consensus-gossip-guard, default false); with it off nothing here is
// installed and the pubsub options and the consensus topic validator are
// exactly those of the guard-less node.
//
// With it on, three things change together:
//
//	(a) an app-specific RPC inspector keeps one token bucket per sending
//	    peer for the consensus topics (hotstuff consensus and H2-v4). A
//	    consensus message over its peer's budget is removed from the RPC
//	    before pubsub sees it: before IDONTWANT (Preprocess), before the
//	    validate queue and before any seen mark, so a copy of the same
//	    message from another peer is still taken. Control messages and other
//	    topics in the same RPC are untouched.
//	(b) the hotstuff consensus topic validator is registered inline and
//	    verifies BLS before forwarding (internal/consensus/hotstuff, reading
//	    ConsensusGossipGuardEnabled from this service);
//	(c) IDontWantMessageThreshold is raised above the gossip wire cap, so no
//	    IDONTWANT is ever sent for a message before it is validated.
//
// Under the connection allowlist (phase 1) every sender is a configured
// peer, so the budget is per configured peer. Without the list every peer
// gets its own budget.
//
// The budget has two lanes per peer (coordinator ruling, design note
// section 12 (1)):
//
//   - own-signed: a message whose signer index (read by a cheap decode, no
//     BLS) equals the validator index operator config maps to the sending
//     peer id. Small bucket, about twice one signer's messages per view.
//     When it is empty the message falls through to the relay lane.
//   - relay: everything else, the budget above.
//
// So an honest member that relays more than its budget (an old-version
// forwarder in a mixed fleet) still gets its own votes through. A wrong
// mapping only moves that member's own messages to the relay lane; it never
// decides validity. The decoder comes from the consensus layer
// (SetConsensusSignerLane), so this package does not import hotstuff.

package p2p

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
)

const (
	// DefaultConsensusGossipBudget is the number of consensus messages one
	// peer may send per DefaultConsensusGossipWindow. An honest peer sends
	// each consensus message at most once per link: about 3n+4 per view
	// (n = 7: 25), in one burst. The budget is ~5 bursts per second, which
	// is also the bucket depth.
	DefaultConsensusGossipBudget = 128
	// DefaultConsensusGossipWindow is the refill period of the budget.
	DefaultConsensusGossipWindow = time.Second
	// DefaultConsensusGossipOwnBudget is the own-signed lane: messages per
	// DefaultConsensusGossipOwnWindow, also the burst. One signer sends
	// Vote, CommitVote and Timeout per view, plus Proposal and NewView as
	// leader: at most 5, so 16 is about twice that with re-sends, per
	// one-second view.
	DefaultConsensusGossipOwnBudget = 16
	// DefaultConsensusGossipOwnWindow is the refill period of the own lane.
	DefaultConsensusGossipOwnWindow = time.Second
	// DefaultConsensusGossipDecodeBudget is the shared signer-decode budget
	// per peer per Window (ConsensusGossipGuardConfig.DecodeBudget).
	DefaultConsensusGossipDecodeBudget = 4096
	// consensusOwnDecodeFactor sizes the own-decode allowance, used when
	// the shared decode budget is spent: this many times OwnBudget per
	// OwnWindow, so a peer's own messages are still found under a flood
	// above the shared budget.
	consensusOwnDecodeFactor = 4

	// consensusGuardMaxPeers caps the per-peer state of each map (buckets,
	// own buckets, drop counts; review S4). Above it new peers share one
	// overflow entry (so a map holds at most this plus one), so a peer-id churner cannot grow the maps; the node's
	// connection limits keep honest peers far below it.
	consensusGuardMaxPeers = 4096
	// consensusGuardSweepEvery is how often idle per-peer state is removed:
	// a bucket that would be full again is the same as no bucket.
	consensusGuardSweepEvery = time.Minute
	// consensusGuardNewPeerFillDiv: an unknown peer's new relay bucket
	// starts at burst / this (third review NS2).
	consensusGuardNewPeerFillDiv = 4
)

// consensusGuardOverflowPeer keys the shared state of peers above
// consensusGuardMaxPeers (an empty peer.ID is never a real peer).
const consensusGuardOverflowPeer = peer.ID("")

// ConsensusSignerDecoder returns the signer index of one consensus gossip
// message (topic and raw data as received) without verifying anything; ok
// is false for a message with no single signer or one it cannot decode.
// An alias, so the consensus layer can pass a plain func without importing
// this package.
type ConsensusSignerDecoder = func(topic string, data []byte) (signer int, ok bool)

type signerLane struct {
	decode    ConsensusSignerDecoder
	peerIndex map[peer.ID]int
}

// ConsensusGossipGuardConfig sizes the per-peer budget (a).
type ConsensusGossipGuardConfig struct {
	Budget int           // messages per Window per peer; also the burst
	Window time.Duration // refill period
	// OwnBudget / OwnWindow size the own-signed lane.
	OwnBudget int
	OwnWindow time.Duration
	// DecodeBudget is the number of signer decodes per Window per mapped
	// peer charged to copies that are not the peer's own (review S5, third
	// review NB1); 0 means DefaultConsensusGossipDecodeBudget. It is sized
	// for the wire rate of a relayed flood, not for the admit rate: a
	// member relaying a flood must still have its own messages decoded
	// (and so put on the own lane). Snappy plus the SSZ header read of a
	// consensus message costs a few microseconds, so the default bounds the
	// decode to a few percent of a core per peer.
	DecodeBudget int
}

func (c ConsensusGossipGuardConfig) withDefaults() ConsensusGossipGuardConfig {
	if c.Budget <= 0 {
		c.Budget = DefaultConsensusGossipBudget
	}
	if c.Window <= 0 {
		c.Window = DefaultConsensusGossipWindow
	}
	if c.OwnBudget <= 0 {
		c.OwnBudget = DefaultConsensusGossipOwnBudget
	}
	if c.OwnWindow <= 0 {
		c.OwnWindow = DefaultConsensusGossipOwnWindow
	}
	if c.DecodeBudget <= 0 {
		c.DecodeBudget = DefaultConsensusGossipDecodeBudget
	}
	return c
}

// isConsensusGossipTopic reports whether topic carries consensus messages:
// the hotstuff consensus topic (any fork digest and encoding) or the H2-v4
// topic.
func isConsensusGossipTopic(topic string) bool {
	return strings.Contains(topic, "/"+GossipHotStuffConsensusMessage) || strings.HasPrefix(topic, H2V4Topic)
}

type guardBucket struct {
	tokens float64
	last   time.Time
}

// ConsensusGossipGuard is the per-peer budget of (a). The inspector runs on
// pubsub's event loop, so it must stay cheap: one map lookup and a few
// float operations per consensus message.
type ConsensusGossipGuard struct {
	cfg     ConsensusGossipGuardConfig
	rate    float64 // relay lane tokens per nanosecond
	ownRate float64 // own lane tokens per nanosecond
	now     func() time.Time

	lane atomic.Pointer[signerLane]
	// trusted reports a peer the node chose (allowlisted or static): its
	// relay bucket starts full and never shares the overflow entry.
	trusted atomic.Pointer[func(peer.ID) bool]

	mu         sync.Mutex
	buckets    map[peer.ID]*guardBucket
	ownBuckets map[peer.ID]*guardBucket
	decBuckets map[peer.ID]*guardBucket // shared signer decodes (review S5)
	decRate    float64
	// ownDecBuckets: the own-decode allowance, spent only when the shared
	// decode budget is empty (third review NB1).
	ownDecBuckets map[peer.ID]*guardBucket
	ownDecRate    float64
	dropped       map[peer.ID]uint64
	lastSweep     time.Time

	admittedTotal atomic.Uint64
	droppedTotal  atomic.Uint64
	ownAdmitted   atomic.Uint64 // admitted on the own-signed lane
	ownOverflow   atomic.Uint64 // own-signed, own lane empty, sent to the relay lane
	ownDropped    atomic.Uint64 // own-signed and dropped (both lanes empty)
	decodeSkipped atomic.Uint64 // signer decodes skipped (shared and own-decode budgets spent)
}

// NewConsensusGossipGuard returns a guard with cfg (zero fields: defaults).
func NewConsensusGossipGuard(cfg ConsensusGossipGuardConfig) *ConsensusGossipGuard {
	cfg = cfg.withDefaults()
	return &ConsensusGossipGuard{
		cfg:           cfg,
		rate:          float64(cfg.Budget) / float64(cfg.Window.Nanoseconds()),
		ownRate:       float64(cfg.OwnBudget) / float64(cfg.OwnWindow.Nanoseconds()),
		now:           time.Now,
		buckets:       make(map[peer.ID]*guardBucket),
		ownBuckets:    make(map[peer.ID]*guardBucket),
		decBuckets:    make(map[peer.ID]*guardBucket),
		decRate:       float64(cfg.DecodeBudget) / float64(cfg.Window.Nanoseconds()),
		ownDecBuckets: make(map[peer.ID]*guardBucket),
		ownDecRate:    float64(consensusOwnDecodeFactor*cfg.OwnBudget) / float64(cfg.OwnWindow.Nanoseconds()),
		dropped:       make(map[peer.ID]uint64),
	}
}

// SetSignerLane turns the own-signed lane on: decode reads a message's
// signer index, peerIndex is the operator's peer id to validator index map
// (the member list's "<index>=<peer id>" entries). Either empty turns the
// lane off, and every message is on the relay lane.
func (g *ConsensusGossipGuard) SetSignerLane(decode ConsensusSignerDecoder, peerIndex map[peer.ID]int) {
	if decode == nil || len(peerIndex) == 0 {
		g.lane.Store(nil)
		return
	}
	m := make(map[peer.ID]int, len(peerIndex))
	for p, i := range peerIndex {
		m[p] = i
	}
	g.lane.Store(&signerLane{decode: decode, peerIndex: m})
}

// Config returns the guard's effective budget.
func (g *ConsensusGossipGuard) Config() ConsensusGossipGuardConfig { return g.cfg }

// take spends one token of from's relay bucket; false when it is empty.
func (g *ConsensusGossipGuard) take(from peer.ID, now time.Time, known bool) bool {
	return takeToken(g.buckets, from, now, g.cfg.Budget, g.rate, known)
}

// takeOwn spends one token of from's own-signed bucket.
func (g *ConsensusGossipGuard) takeOwn(from peer.ID, now time.Time) bool {
	return takeToken(g.ownBuckets, from, now, g.cfg.OwnBudget, g.ownRate, true)
}

// SetTrustedPeers sets the test for peers the node chose (allowlisted or
// static); nil clears it.
func (g *ConsensusGossipGuard) SetTrustedPeers(trusted func(peer.ID) bool) {
	if trusted == nil {
		g.trusted.Store(nil)
		return
	}
	g.trusted.Store(&trusted)
}

// knownPeer: from is mapped to a member index or trusted.
func (g *ConsensusGossipGuard) knownPeer(from peer.ID) bool {
	if lane := g.lane.Load(); lane != nil {
		if _, ok := lane.peerIndex[from]; ok {
			return true
		}
	}
	if t := g.trusted.Load(); t != nil {
		return (*t)(from)
	}
	return false
}

// noteDropLocked counts a drop for from, in the overflow entry once the
// map holds consensusGuardMaxPeers peers.
func (g *ConsensusGossipGuard) noteDropLocked(from peer.ID, known bool) {
	if _, ok := g.dropped[from]; !ok && !known && len(g.dropped) >= consensusGuardMaxPeers {
		from = consensusGuardOverflowPeer
	}
	g.dropped[from]++
}

// sweepLocked removes, at most once per consensusGuardSweepEvery, the
// buckets that would be full again (idle peers, disconnected ones
// included) and the drop counts of peers with no bucket left (review S4).
func (g *ConsensusGossipGuard) sweepLocked(now time.Time) {
	if now.Sub(g.lastSweep) < consensusGuardSweepEvery {
		return
	}
	g.lastSweep = now
	sweepBuckets(g.buckets, now, g.cfg.Budget, g.rate)
	sweepBuckets(g.ownBuckets, now, g.cfg.OwnBudget, g.ownRate)
	sweepBuckets(g.decBuckets, now, g.cfg.DecodeBudget, g.decRate)
	sweepBuckets(g.ownDecBuckets, now, consensusOwnDecodeFactor*g.cfg.OwnBudget, g.ownDecRate)
	for p := range g.dropped {
		if _, ok := g.buckets[p]; !ok {
			delete(g.dropped, p)
		}
	}
}

func sweepBuckets(buckets map[peer.ID]*guardBucket, now time.Time, burst int, rate float64) {
	for p, b := range buckets {
		if b.tokens+float64(now.Sub(b.last).Nanoseconds())*rate >= float64(burst) {
			delete(buckets, p)
		}
	}
}

// decodeAllowanceLocked returns, for from, the signer decodes the shared
// budget allows now, the own-decode allowance (used only once the shared
// one is spent) and its own-lane tokens (third review NB1).
func (g *ConsensusGossipGuard) decodeAllowanceLocked(from peer.ID, now time.Time) (shared, ownDec, ownLane int) {
	shared = int(peekTokens(g.decBuckets, from, now, g.cfg.DecodeBudget, g.decRate, true))
	ownDec = int(peekTokens(g.ownDecBuckets, from, now, consensusOwnDecodeFactor*g.cfg.OwnBudget, g.ownDecRate, true))
	ownLane = int(peekTokens(g.ownBuckets, from, now, g.cfg.OwnBudget, g.ownRate, true))
	return shared, ownDec, ownLane
}

// chargeDecodes takes the decodes used from from's shared and own-decode
// buckets and counts the consensus messages not decoded.
func (g *ConsensusGossipGuard) chargeDecodes(from peer.ID, now time.Time, shared, ownDec, skipped int) {
	if skipped > 0 {
		g.decodeSkipped.Add(uint64(skipped))
	}
	if shared == 0 && ownDec == 0 {
		return
	}
	g.mu.Lock()
	for i := 0; i < shared; i++ {
		takeToken(g.decBuckets, from, now, g.cfg.DecodeBudget, g.decRate, true)
	}
	for i := 0; i < ownDec; i++ {
		takeToken(g.ownDecBuckets, from, now, consensusOwnDecodeFactor*g.cfg.OwnBudget, g.ownDecRate, true)
	}
	g.mu.Unlock()
}

// peekTokens is the tokens from's bucket would hold now, without taking.
func peekTokens(buckets map[peer.ID]*guardBucket, from peer.ID, now time.Time, burst int, rate float64, known bool) float64 {
	b, ok := buckets[from]
	if !ok && !known && len(buckets) >= consensusGuardMaxPeers {
		b, ok = buckets[consensusGuardOverflowPeer]
	}
	if !ok {
		return newBucketTokens(burst, known)
	}
	t := b.tokens
	if el := now.Sub(b.last); el > 0 {
		t += float64(el.Nanoseconds()) * rate
	}
	if max := float64(burst); t > max {
		t = max
	}
	return t
}

// newBucketTokens is a new bucket's fill (third review NS2): full for a
// known peer (mapped to a member index, allowlisted or a static peer), a
// quarter of the burst for any other, so a peer-id churner gets no full
// burst per new id.
func newBucketTokens(burst int, known bool) float64 {
	if known {
		return float64(burst)
	}
	return float64(burst) / consensusGuardNewPeerFillDiv
}

// takeToken takes one token from from's bucket. A new unknown peer above
// consensusGuardMaxPeers uses the shared overflow bucket; a known peer is
// never put there (third review NS2), its own entries are bounded by the
// member and allowlist sizes.
func takeToken(buckets map[peer.ID]*guardBucket, from peer.ID, now time.Time, burst int, rate float64, known bool) bool {
	b, ok := buckets[from]
	if !ok && !known && len(buckets) >= consensusGuardMaxPeers {
		from = consensusGuardOverflowPeer
		b, ok = buckets[from]
	}
	if !ok {
		b = &guardBucket{tokens: newBucketTokens(burst, known), last: now}
		buckets[from] = b
	} else if el := now.Sub(b.last); el > 0 {
		b.tokens += float64(el.Nanoseconds()) * rate
		if max := float64(burst); b.tokens > max {
			b.tokens = max
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Inspect is the app-specific RPC inspector. It removes the consensus
// messages over the sender's budget from rpc and never refuses the whole
// RPC, so control messages and other topics in it are processed as before.
func (g *ConsensusGossipGuard) Inspect(from peer.ID, rpc *pubsub.RPC) error {
	if rpc == nil || len(rpc.Publish) == 0 {
		return nil
	}
	// Own-signed flags first, outside the lock: the decode is the only
	// per-message cost beyond the bucket.
	var own []bool
	if lane := g.lane.Load(); lane != nil {
		if idx, mapped := lane.peerIndex[from]; mapped {
			// Third review NB1: the decode budget sits behind the lane
			// split. A decode that finds the peer's own message, while
			// its own lane has tokens, is not charged to the shared
			// budget (it is paid by the own lane); every other decode
			// is. Once the shared budget is spent, the own-decode
			// allowance keeps decoding, so a relayed flood above the
			// shared budget cannot hide the peer's own messages.
			now := g.now()
			g.mu.Lock()
			shared, ownDec, ownLane := g.decodeAllowanceLocked(from, now)
			g.mu.Unlock()
			usedShared, usedOwnDec, skipped := 0, 0, 0
			for i, m := range rpc.Publish {
				if !isConsensusGossipTopic(m.GetTopic()) {
					continue
				}
				fromShared := usedShared < shared
				if !fromShared && usedOwnDec >= ownDec {
					skipped++ // relay lane, undecoded
					continue
				}
				s, ok := lane.decode(m.GetTopic(), m.GetData())
				isOwn := ok && s == idx
				switch {
				case !fromShared:
					usedOwnDec++
				case isOwn && ownLane > 0:
					// paid by the own lane below
				default:
					usedShared++
				}
				if isOwn {
					if ownLane > 0 {
						ownLane--
					}
					if own == nil {
						own = make([]bool, len(rpc.Publish))
					}
					own[i] = true
				}
			}
			g.chargeDecodes(from, now, usedShared, usedOwnDec, skipped)
		}
	}
	var kept []*pb.Message
	trimmed := false
	known := g.knownPeer(from)
	now := g.now()
	g.mu.Lock()
	g.sweepLocked(now)
	for i, m := range rpc.Publish {
		if !isConsensusGossipTopic(m.GetTopic()) {
			if trimmed {
				kept = append(kept, m)
			}
			continue
		}
		isOwn := own != nil && own[i]
		if isOwn {
			if g.takeOwn(from, now) {
				g.ownAdmitted.Add(1)
				g.admittedTotal.Add(1)
				if trimmed {
					kept = append(kept, m)
				}
				continue
			}
			g.ownOverflow.Add(1)
		}
		if g.take(from, now, known) {
			g.admittedTotal.Add(1)
			if trimmed {
				kept = append(kept, m)
			}
			continue
		}
		g.droppedTotal.Add(1)
		g.noteDropLocked(from, known)
		if isOwn {
			g.ownDropped.Add(1)
		}
		if !trimmed {
			trimmed = true
			kept = append(make([]*pb.Message, 0, len(rpc.Publish)), rpc.Publish[:i]...)
		}
	}
	g.mu.Unlock()
	if trimmed {
		rpc.Publish = kept
	}
	return nil
}

// ConsensusGossipGuardStats are the guard's counters.
type ConsensusGossipGuardStats struct {
	Admitted uint64
	Dropped  uint64
	// DroppedByPeer is the number of consensus messages dropped per
	// sending peer.
	DroppedByPeer map[peer.ID]uint64
	// Own-signed lane: admitted on it, overflowed to the relay lane, and
	// dropped with both lanes empty.
	OwnAdmitted, OwnOverflow, OwnDropped uint64
	// DecodeSkipped counts signer decodes not run: shared and own-decode
	// budgets both spent (review S5, third review NB1).
	DecodeSkipped uint64
}

// Stats returns the guard's counters.
func (g *ConsensusGossipGuard) Stats() ConsensusGossipGuardStats {
	g.mu.Lock()
	by := make(map[peer.ID]uint64, len(g.dropped))
	for p, n := range g.dropped {
		by[p] = n
	}
	g.mu.Unlock()
	return ConsensusGossipGuardStats{Admitted: g.admittedTotal.Load(), Dropped: g.droppedTotal.Load(), DroppedByPeer: by,
		OwnAdmitted: g.ownAdmitted.Load(), OwnOverflow: g.ownOverflow.Load(), OwnDropped: g.ownDropped.Load(),
		DecodeSkipped: g.decodeSkipped.Load()}
}

// ConsensusGossipIDontWantThreshold is the IDONTWANT threshold with the
// guard on (design note section 7(c), review S2): one byte above the
// largest snappy encoding of a profile-1 consensus message
// (hotstuff.MaxConsensusWireMsg = snappy.MaxEncodedLen(64 KiB); a hotstuff
// test pins the equality, this package cannot import hotstuff).
//
// Trade-off: pubsub sends IDONTWANT in Preprocess, after the RPC inspector
// but before validation. Above this size an IDONTWANT for a consensus
// message is never sent, so no copy is suppressed before it is validated.
// Blocks and transactions larger than it keep IDONTWANT (raising it to the
// wire cap, as the prototype did, switched IDONTWANT off for them for no
// consensus gain); those between the default 1 KiB and this size lose it on
// guard nodes and cost some duplicate bandwidth.
const ConsensusGossipIDontWantThreshold = 32 + (64 << 10) + (64<<10)/6 + 1

// consensusGossipGuardParams applies (c) to p: no IDONTWANT for a message up
// to the consensus wire maximum, so none is sent for a consensus message
// before validation.
func consensusGossipGuardParams(p pubsub.GossipSubParams) pubsub.GossipSubParams {
	p.IDontWantMessageThreshold = ConsensusGossipIDontWantThreshold
	return p
}

// ConsensusGossipGuardEnabled reports whether the guard is on;
// the hotstuff service reads it to register its validator inline with BLS
// verification (b).
func (s *Service) ConsensusGossipGuardEnabled() bool { return s.gossipGuard != nil }

// SetConsensusSignerLane turns on the guard's own-signed lane (see
// ConsensusGossipGuard.SetSignerLane); false when the guard is off.
func (s *Service) SetConsensusSignerLane(decode ConsensusSignerDecoder, peerIndex map[peer.ID]int) bool {
	if s.gossipGuard == nil {
		return false
	}
	s.gossipGuard.SetSignerLane(decode, peerIndex)
	return true
}

// ConsensusGossipGuard returns the guard, nil when off.
func (s *Service) ConsensusGossipGuard() *ConsensusGossipGuard { return s.gossipGuard }

// checkConsensusGossipGuardScoring refuses the guard together with peer
// scoring that penalises broken promises (amendment 2 C, coordinator ruling
// on third review NS1). The guard drops consensus messages before pubsub's
// promise tracking sees them, so an IWANT answered with a message the guard
// dropped counts as a broken promise of an honest peer; with a non-zero
// behaviour penalty weight that would score honest validators down under a
// flood. The weight is never zeroed silently: the operator passes
// --p2p.behaviour-penalty-weight 0 with the guard (a relay keeps discovery
// and scoring that way), or runs with --p2p.no-discovery (no peer scoring;
// fine on allowlisted validators). A positive weight is refused always.
func (s *Service) checkConsensusGossipGuardScoring() error {
	if w := s.cfg.BehaviourPenaltyWeight; w != nil && *w > 0 {
		return fmt.Errorf("p2p: --p2p.behaviour-penalty-weight %v is positive; it must be 0 or negative", *w)
	}
	if !s.cfg.ConsensusGossipGuard || !s.peerScoringEnabled() {
		return nil
	}
	params, _ := s.scoringParams()
	if params.BehaviourPenaltyWeight == 0 {
		return nil
	}
	return fmt.Errorf("p2p: --p2p.consensus-gossip-guard cannot run with peer scoring on (discovery on) and "+
		"--p2p.behaviour-penalty-weight %v (behaviour / broken-promise penalty weight): the guard's drops would count "+
		"as broken promises of honest peers; pass --p2p.behaviour-penalty-weight 0 with the guard, "+
		"run with --p2p.no-discovery (no peer scoring), or turn the guard off", params.BehaviourPenaltyWeight)
}

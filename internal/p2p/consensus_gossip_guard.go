// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// PROTOTYPE (branch perf/gossip-verify-proto, not for merge): the consensus
// gossip guard of docs/design/consensus-gossip-verify-before-forward.md,
// sections 7 and 10. Off unless P2PConfig.ConsensusGossipGuard is set
// (--p2p.consensus-gossip-guard); with it off nothing here is installed and
// the pubsub options are exactly those of main.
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

package p2p

import (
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
)

// ConsensusGossipGuardConfig sizes the per-peer budget (a).
type ConsensusGossipGuardConfig struct {
	Budget int           // messages per Window per peer; also the burst
	Window time.Duration // refill period
}

func (c ConsensusGossipGuardConfig) withDefaults() ConsensusGossipGuardConfig {
	if c.Budget <= 0 {
		c.Budget = DefaultConsensusGossipBudget
	}
	if c.Window <= 0 {
		c.Window = DefaultConsensusGossipWindow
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
	cfg  ConsensusGossipGuardConfig
	rate float64 // tokens per nanosecond
	now  func() time.Time

	mu      sync.Mutex
	buckets map[peer.ID]*guardBucket
	dropped map[peer.ID]uint64

	admittedTotal atomic.Uint64
	droppedTotal  atomic.Uint64
}

// NewConsensusGossipGuard returns a guard with cfg (zero fields: defaults).
func NewConsensusGossipGuard(cfg ConsensusGossipGuardConfig) *ConsensusGossipGuard {
	cfg = cfg.withDefaults()
	return &ConsensusGossipGuard{
		cfg:     cfg,
		rate:    float64(cfg.Budget) / float64(cfg.Window.Nanoseconds()),
		now:     time.Now,
		buckets: make(map[peer.ID]*guardBucket),
		dropped: make(map[peer.ID]uint64),
	}
}

// Config returns the guard's effective budget.
func (g *ConsensusGossipGuard) Config() ConsensusGossipGuardConfig { return g.cfg }

// take spends one token of from's bucket; false when it is empty.
func (g *ConsensusGossipGuard) take(from peer.ID, now time.Time) bool {
	b, ok := g.buckets[from]
	if !ok {
		b = &guardBucket{tokens: float64(g.cfg.Budget), last: now}
		g.buckets[from] = b
	} else if el := now.Sub(b.last); el > 0 {
		b.tokens += float64(el.Nanoseconds()) * g.rate
		if max := float64(g.cfg.Budget); b.tokens > max {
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
	var kept []*pb.Message
	trimmed := false
	now := g.now()
	g.mu.Lock()
	for i, m := range rpc.Publish {
		if !isConsensusGossipTopic(m.GetTopic()) {
			if trimmed {
				kept = append(kept, m)
			}
			continue
		}
		if g.take(from, now) {
			g.admittedTotal.Add(1)
			if trimmed {
				kept = append(kept, m)
			}
			continue
		}
		g.droppedTotal.Add(1)
		g.dropped[from]++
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
}

// Stats returns the guard's counters.
func (g *ConsensusGossipGuard) Stats() ConsensusGossipGuardStats {
	g.mu.Lock()
	by := make(map[peer.ID]uint64, len(g.dropped))
	for p, n := range g.dropped {
		by[p] = n
	}
	g.mu.Unlock()
	return ConsensusGossipGuardStats{Admitted: g.admittedTotal.Load(), Dropped: g.droppedTotal.Load(), DroppedByPeer: by}
}

// consensusGossipGuardParams applies (c) to p: no IDONTWANT for any message
// the router can carry, so none is sent before validation.
func consensusGossipGuardParams(p pubsub.GossipSubParams) pubsub.GossipSubParams {
	p.IDontWantMessageThreshold = int(GossipMaxSize()) + 1
	return p
}

// ConsensusGossipGuardEnabled reports whether the prototype guard is on;
// the hotstuff service reads it to register its validator inline with BLS
// verification (b).
func (s *Service) ConsensusGossipGuardEnabled() bool { return s.gossipGuard != nil }

// ConsensusGossipGuard returns the guard, nil when off.
func (s *Service) ConsensusGossipGuard() *ConsensusGossipGuard { return s.gossipGuard }

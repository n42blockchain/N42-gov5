package p2p

import (
	"sync/atomic"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/prometheus/client_golang/prometheus"
)

// Compile-time check that gossipTracer implements pubsub.RawTracer.
var _ = pubsub.RawTracer(gossipTracer{})

// gossipTracer implements pubsub.RawTracer to collect Prometheus metrics
// for messages received and broadcasted through GossipSub.
type gossipTracer struct {
	host host.Host
	// drops counts, per drop point, the consensus-topic messages this
	// service dropped (nil: not counted). Read by GossipDropCounters.
	drops *gossipDropCounters
}

// gossipDropCounters are the consensus-topic drop counters by pubsub drop
// point (design note consensus-gossip-verify-before-forward, section 7);
// kept only while the consensus gossip guard is on.
type gossipDropCounters struct {
	queueFull     atomic.Uint64 // validate queue full (before the seen mark)
	throttled     atomic.Uint64 // async validation throttled (after the seen mark)
	ignored       atomic.Uint64 // validator Ignore
	rejected      atomic.Uint64 // validator Reject
	duplicate     atomic.Uint64 // already seen
	delivered     atomic.Uint64 // delivered to the local subscription
	validated     atomic.Uint64 // entered validation (marked seen)
	undeliverable atomic.Uint64 // local subscriber too slow
	throttledPeer atomic.Uint64 // router peer gater (all topics)
	droppedRPC    atomic.Uint64 // outbound RPCs dropped, queue full (all topics)
}

// GossipDropCounts is a snapshot of gossipDropCounters.
type GossipDropCounts struct {
	QueueFull, Throttled, Ignored, Rejected, Duplicate, Delivered, Validated, Undeliverable uint64
	ThrottledPeer, DroppedOutboundRPC                                                       uint64
}

func (c *gossipDropCounters) snapshot() GossipDropCounts {
	if c == nil {
		return GossipDropCounts{}
	}
	return GossipDropCounts{
		QueueFull: c.queueFull.Load(), Throttled: c.throttled.Load(), Ignored: c.ignored.Load(),
		Rejected: c.rejected.Load(), Duplicate: c.duplicate.Load(), Delivered: c.delivered.Load(),
		Validated: c.validated.Load(), Undeliverable: c.undeliverable.Load(),
		ThrottledPeer: c.throttledPeer.Load(), DroppedOutboundRPC: c.droppedRPC.Load(),
	}
}

// consensusMsg reports whether msg is on a consensus topic and counted.
func (g gossipTracer) consensusMsg(msg *pubsub.Message) bool {
	return g.drops != nil && msg != nil && msg.Topic != nil && isConsensusGossipTopic(*msg.Topic)
}

func (g gossipTracer) AddPeer(_ peer.ID, _ protocol.ID) {}
func (g gossipTracer) RemovePeer(_ peer.ID)             {}

// OnNewOutboundStream / OnClosedOutboundStream are required by
// pubsub.RawTracer as of go-libp2p-pubsub v0.16.0. No metric is recorded —
// they mirror upstream's own gossipTracer no-ops for outbound-stream lifecycle.
func (g gossipTracer) OnNewOutboundStream(_ peer.ID, _ protocol.ID) {}
func (g gossipTracer) OnClosedOutboundStream(_ peer.ID)             {}

func (g gossipTracer) Join(topic string) {
	pubsubTopicsActive.WithLabelValues(topic).Set(1)
}

func (g gossipTracer) Leave(topic string) {
	pubsubTopicsActive.WithLabelValues(topic).Set(0)
}

func (g gossipTracer) Graft(_ peer.ID, topic string) {
	pubsubTopicsGraft.WithLabelValues(topic).Inc()
}

func (g gossipTracer) Prune(_ peer.ID, topic string) {
	pubsubTopicsPrune.WithLabelValues(topic).Inc()
}

func (g gossipTracer) ValidateMessage(msg *pubsub.Message) {
	if msg == nil || msg.Topic == nil {
		return
	}
	pubsubMessageValidate.WithLabelValues(*msg.Topic).Inc()
	if g.consensusMsg(msg) {
		g.drops.validated.Add(1)
	}
}

func (g gossipTracer) DeliverMessage(msg *pubsub.Message) {
	if msg == nil || msg.Topic == nil {
		return
	}
	pubsubMessageDeliver.WithLabelValues(*msg.Topic).Inc()
	if g.consensusMsg(msg) {
		g.drops.delivered.Add(1)
	}
}

func (g gossipTracer) RejectMessage(msg *pubsub.Message, reason string) {
	if msg == nil || msg.Topic == nil {
		return
	}
	pubsubMessageReject.WithLabelValues(*msg.Topic).Inc()
	if !g.consensusMsg(msg) {
		return
	}
	switch reason {
	case pubsub.RejectValidationQueueFull:
		g.drops.queueFull.Add(1)
	case pubsub.RejectValidationThrottled:
		g.drops.throttled.Add(1)
	case pubsub.RejectValidationIgnored:
		g.drops.ignored.Add(1)
	default:
		g.drops.rejected.Add(1)
	}
}

func (g gossipTracer) DuplicateMessage(msg *pubsub.Message) {
	if msg == nil || msg.Topic == nil {
		return
	}
	pubsubMessageDuplicate.WithLabelValues(*msg.Topic).Inc()
	if g.consensusMsg(msg) {
		g.drops.duplicate.Add(1)
	}
}

func (g gossipTracer) UndeliverableMessage(msg *pubsub.Message) {
	if msg == nil || msg.Topic == nil {
		return
	}
	pubsubMessageUndeliverable.WithLabelValues(*msg.Topic).Inc()
	if g.consensusMsg(msg) {
		g.drops.undeliverable.Add(1)
	}
	// The library drops the message for a subscriber whose queue is full and
	// says so only in its own Info log. Surface it: a dropped consensus
	// message is a missing vote or timeout.
	if n := undeliverableMessages.Add(1); n <= 5 || n%1000 == 0 {
		log.Warn("Gossip message dropped: a local subscriber's queue is full",
			"topic", *msg.Topic, "dropped", n)
	}
}

// undeliverableMessages counts UndeliverableMessage events process-wide, to
// throttle the warning above.
var undeliverableMessages atomic.Uint64

func (g gossipTracer) ThrottlePeer(p peer.ID) {
	agent := agentFromPid(p, g.host.Peerstore())
	pubsubPeerThrottle.WithLabelValues(agent).Inc()
	if g.drops != nil {
		g.drops.throttledPeer.Add(1)
	}
}

func (g gossipTracer) RecvRPC(rpc *pubsub.RPC) {
	recordRPCMetrics(pubsubRPCSubRecv, pubsubRPCRecv, rpc)
}

func (g gossipTracer) SendRPC(rpc *pubsub.RPC, _ peer.ID) {
	recordRPCMetrics(pubsubRPCSubSent, pubsubRPCSent, rpc)
}

// SendRPCCompleted is a no-op; required by pubsub.RawTracer since go-libp2p-pubsub v0.19.
func (g gossipTracer) SendRPCCompleted(_ *pubsub.RPC, _ peer.ID, _ time.Duration) {}

func (g gossipTracer) DropRPC(rpc *pubsub.RPC, _ peer.ID) {
	recordRPCMetrics(pubsubRPCSubDrop, pubsubRPCDrop, rpc)
	if g.drops != nil {
		g.drops.droppedRPC.Add(1)
	}
}

// recordRPCMetrics records subscription and control message metrics from an RPC.
func recordRPCMetrics(subCounter prometheus.Counter, controlGauge *prometheus.CounterVec, rpc *pubsub.RPC) {
	subCounter.Add(float64(len(rpc.Subscriptions)))
	if rpc.Control != nil {
		controlGauge.WithLabelValues("graft").Add(float64(len(rpc.Control.Graft)))
		controlGauge.WithLabelValues("prune").Add(float64(len(rpc.Control.Prune)))
		controlGauge.WithLabelValues("ihave").Add(float64(len(rpc.Control.Ihave)))
		controlGauge.WithLabelValues("iwant").Add(float64(len(rpc.Control.Iwant)))
	}
}

package p2p

import (
	"context"
	"encoding/hex"
	"strings"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"

	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/p2p/peers/peerdata"
)

const (
	// Overlay parameters.
	gossipSubD   = 8
	gossipSubDlo = 6

	// Gossip parameters.
	gossipSubMcacheLen    = 6
	gossipSubMcacheGossip = 3

	gossipSubHeartbeatInterval = 700 * time.Millisecond

	digestLength      = 4
	gossipTopicPrefix = "/n42/"

	defaultPeerWaitTimeout = 30 * time.Second
)

var errInvalidTopic = errors.New("invalid topic format")

// GossipMaxSize is the message-size cap handed to the pubsub router. It tracks
// the encoder's gossip bound — including N42_MAX_GOSSIP_MB — instead of being
// pinned at 1 MiB. Pinned, it silently capped the network at the default no
// matter what the knob said: block producers would size blocks to the raised
// budget, the encoder would accept them, and libp2p would then refuse to
// publish, leaving the chain on whatever direct-push path remained.
func GossipMaxSize() uint64 { return encoder.MaxGossipWireSize() }

// JoinTopic joins a PubSub topic, returning the existing handle if already joined.
func (s *Service) JoinTopic(topic string, opts ...pubsub.TopicOpt) (*pubsub.Topic, error) {
	s.joinedTopicsLock.Lock()
	defer s.joinedTopicsLock.Unlock()

	if _, ok := s.joinedTopics[topic]; !ok {
		topicHandle, err := s.pubsub.Join(topic, opts...)
		if err != nil {
			return nil, err
		}
		s.joinedTopics[topic] = topicHandle
	}

	return s.joinedTopics[topic], nil
}

// LeaveTopic closes a topic and removes it from the joined topics map.
// Returns an error if there are outstanding event handlers or subscriptions.
func (s *Service) LeaveTopic(topic string) error {
	s.joinedTopicsLock.Lock()
	defer s.joinedTopicsLock.Unlock()

	if t, ok := s.joinedTopics[topic]; ok {
		if err := t.Close(); err != nil {
			return err
		}
		delete(s.joinedTopics, topic)
	}
	return nil
}

// PublishToTopic joins (if necessary) and publishes a message to a PubSub topic.
// It waits up to defaultPeerWaitTimeout for at least one peer to be available.
func (s *Service) PublishToTopic(ctx context.Context, topic string, data []byte, opts ...pubsub.PubOpt) error {
	topicHandle, err := s.JoinTopic(topic)
	if err != nil {
		return err
	}

	timeout := time.After(defaultPeerWaitTimeout)
	for {
		if peers := len(topicHandle.ListPeers()); peers > 0 || s.cfg.MinSyncPeers == 0 {
			// Publishing into a topic nobody is subscribed to succeeds. With
			// MinSyncPeers at 0 -- which every local fleet sets -- this loop
			// does not even wait, so a caller sees nothing but success while
			// its messages go nowhere. That is how a dead transaction-gossip
			// pipeline reported "1000 published, 0 failed" for ten minutes.
			// Say it out loud instead, rate-limited so a topic that is
			// legitimately quiet cannot flood the log.
			if peers == 0 {
				s.warnEmptyTopic(topic)
			}
			return topicHandle.Publish(ctx, data, opts...)
		}
		select {
		case <-ctx.Done():
			return errors.Wrapf(ctx.Err(), "unable to find requisite number of peers for topic %s, 0 peers found to publish to", topic)
		case <-timeout:
			return errors.Errorf("timeout waiting for peers for topic %s after %v", topic, defaultPeerWaitTimeout)
		default:
			time.Sleep(100 * time.Millisecond)
		}
	}
}

// subscriberPollInterval is how often PublishToTopicWhenSubscribed re-reads the
// topic's subscriber count while waiting.
const subscriberPollInterval = 100 * time.Millisecond

// subscriberTarget caps the wanted number of topic subscribers at the number
// of connected peers that speak pubsub, so a node with fewer connections than
// the target does not wait for subscribers that cannot exist. It never drops
// below one while target > 0: with no pubsub peer at all the message would
// reach nobody.
func subscriberTarget(target, pubsubPeers int) int {
	if target <= 0 {
		return 0
	}
	if pubsubPeers < 1 {
		pubsubPeers = 1
	}
	return min(target, pubsubPeers)
}

// subscribersReady reports whether a topic with the given number of subscribed
// peers may be published to. It deliberately counts subscribers, not the
// GossipSub mesh: pubsub.MinTopicSize asks the router's EnoughPeers, which
// counts len(mesh[topic]), and the mesh is held near D (8) and pruned above
// Dhi (12), so a target above ~12 can never be met however many peers
// subscribe.
func subscribersReady(subscribed, pubsubPeers, target int) bool {
	return subscribed >= subscriberTarget(target, pubsubPeers)
}

// waitForSubscribers polls count until subscribersReady holds, maxWait
// passes, or ctx ends. It returns ready=false on the deadline and a non-nil
// error only when ctx ends first.
func waitForSubscribers(ctx context.Context, maxWait time.Duration, target int, count func() (subscribed, pubsubPeers int)) (ready bool, err error) {
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	tick := time.NewTicker(subscriberPollInterval)
	defer tick.Stop()
	for {
		if sub, all := count(); subscribersReady(sub, all, target) {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			return false, nil
		case <-tick.C:
		}
	}
}

// PublishToTopicWhenSubscribed publishes data to topic once at least
// min(minSubscribers, connected pubsub peers) peers are subscribed to it, or
// once maxWait has passed, whichever comes first. Use it instead of
// pubsub.WithReadiness(pubsub.MinTopicSize(n)) whenever n can exceed the mesh
// low-water mark (Dlo): MinTopicSize measures the mesh, not the subscribers,
// and never becomes ready for large n. On the deadline the message is still
// published (late and possibly partial beats never) and a warning is logged.
// It returns an error without publishing only when ctx ends first.
func (s *Service) PublishToTopicWhenSubscribed(ctx context.Context, topic string, data []byte, minSubscribers int, maxWait time.Duration) error {
	topicHandle, err := s.JoinTopic(topic)
	if err != nil {
		return err
	}
	if minSubscribers > 0 {
		count := func() (int, int) {
			return len(topicHandle.ListPeers()), len(s.pubsub.ListPeers(""))
		}
		ready, err := waitForSubscribers(ctx, maxWait, minSubscribers, count)
		if err != nil {
			return errors.Wrapf(err, "waiting for %d subscribers on topic %s", minSubscribers, topic)
		}
		if !ready {
			sub, all := count()
			log.Warn("Publishing before enough peers subscribed to the topic",
				"topic", topic, "subscribed", sub, "pubsubPeers", all,
				"want", subscriberTarget(minSubscribers, all), "waited", maxWait)
		}
	}
	return topicHandle.Publish(ctx, data)
}

// emptyTopicWarnInterval bounds how often a given topic may report that it has
// no subscribers.
const emptyTopicWarnInterval = time.Minute

// warnEmptyTopic reports, at most once a minute per topic, that a message was
// published with no peer subscribed to receive it.
func (s *Service) warnEmptyTopic(topic string) {
	now := time.Now()
	last, ok := s.emptyTopicWarned.Load(topic)
	if ok && now.Sub(last.(time.Time)) < emptyTopicWarnInterval {
		return
	}
	s.emptyTopicWarned.Store(topic, now)
	log.Warn("Publishing to a topic with no subscribed peers; the message reaches nobody", "topic", topic)
}

// SubscribeToTopic joins (if necessary) and subscribes to a PubSub topic,
// applying scoring parameters.
func (s *Service) SubscribeToTopic(topic string, opts ...pubsub.SubOpt) (*pubsub.Subscription, error) {
	topicHandle, err := s.JoinTopic(topic)
	if err != nil {
		return nil, err
	}
	// Per-topic score params are only meaningful when the router is scoring;
	// SetScoreParams rejects them otherwise, and this returns the error, so
	// with scoring off EVERY subscription failed -- including the transaction
	// topic, whose failure is logged but not fatal, so the node came up mute.
	if s.peerScoringEnabled() {
		scoringParams, err := s.topicScoreParams(topic)
		if err != nil {
			return nil, err
		}
		if err := topicHandle.SetScoreParams(scoringParams); err != nil {
			return nil, err
		}
		logGossipParameters(topic, scoringParams)
	}
	return topicHandle.Subscribe(opts...)
}

// peerInspector scrapes peer scoring data and feeds it to the gossip scorer.
func (s *Service) peerInspector(peerMap map[peer.ID]*pubsub.PeerScoreSnapshot) {
	for pid, snap := range peerMap {
		s.peers.Scorers().GossipScorer().SetGossipData(pid, snap.Score,
			snap.BehaviourPenalty, convertTopicScores(snap.Topics))
	}
}

// peerScoringEnabled reports whether the router scores peers. Scoring defends
// against peers this node did not choose; with discovery off the peer set is
// exactly the configured list, so there are none.
func (s *Service) peerScoringEnabled() bool { return !s.cfg.NoDiscovery }

// seenMessagesTTL is how long a message ID stays in the duplicate-suppression
// cache.
//
// libp2p's default is two minutes, which is sized for a public mesh where a
// message can reach a peer long after it was published. The cache holds one
// entry per message for that whole window, so its size is the message rate
// times the TTL: at 6,700 transactions a second that is 800,000 entries, and
// it measured 391 MB of live heap. Propagation across this mesh completes in
// milliseconds, so a much shorter window suppresses exactly the same
// duplicates. It is still two orders of magnitude longer than a round trip,
// which is the margin that matters -- too short and a message that loops back
// slowly is re-processed rather than dropped.
const seenMessagesTTL = 30 * time.Second

// pubsubOptions returns the PubSub configuration options for the GossipSub router.
func (s *Service) pubsubOptions() []pubsub.Option {
	opts := []pubsub.Option{
		pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign),
		pubsub.WithNoAuthor(),
		pubsub.WithMessageIdFn(func(pmsg *pubsubpb.Message) string {
			return MsgID(s.genesisHash, pmsg)
		}),
		pubsub.WithSubscriptionFilter(s),
		pubsub.WithPeerOutboundQueueSize(pubsubQueueSize),
		pubsub.WithMaxMessageSize(int(GossipMaxSize())),
		pubsub.WithValidateQueueSize(pubsubQueueSize),
		pubsub.WithSeenMessagesTTL(seenMessagesTTL),
		pubsub.WithGossipSubParams(s.gossipParams()),
		pubsub.WithRawTracer(s.gossipTracer()),
	}
	// Consensus gossip guard (consensus_gossip_guard.go), off by default:
	// (a) the per-peer consensus budget, before any seen mark. With the
	// guard off this list is unchanged.
	if s.gossipGuard != nil {
		opts = append(opts, pubsub.WithAppSpecificRpcInspector(s.gossipGuard.Inspect))
		cfg := s.gossipGuard.Config()
		log.Info("Consensus gossip guard on", "relayBudget", cfg.Budget, "relayWindow", cfg.Window,
			"ownBudget", cfg.OwnBudget, "ownWindow", cfg.OwnWindow,
			"idontwantThreshold", s.gossipParams().IDontWantMessageThreshold)
	}
	// Peer scoring defends against peers this node did not choose. With
	// discovery off the peer set is exactly the explicit --p2p.peer list, so
	// there are none: every peer is statically configured, and a low score
	// cannot lead to replacing one because there is nothing to replace it
	// with. What scoring does cost is measurable -- 414 MB of live heap in
	// peerScore.DuplicateMessage plus a share of the contention that put
	// pubsub at 37% of this node's mutex wait -- and it is charged per
	// message, so it grows with throughput.
	if s.peerScoringEnabled() {
		opts = append(opts,
			pubsub.WithPeerScore(peerScoringParams()),
			pubsub.WithPeerScoreInspect(s.peerInspector, time.Minute))
	} else {
		log.Info("Peer scoring disabled: discovery is off, so the peer set is the configured list")
	}
	return opts
}

// gossipParams is pubsubGossipParam with, when the consensus gossip guard is
// on, (c): IDONTWANT only above the gossip wire cap. With the guard off it is
// pubsubGossipParam unchanged.
func (s *Service) gossipParams() pubsub.GossipSubParams {
	p := pubsubGossipParam()
	if s.gossipGuard != nil {
		p = consensusGossipGuardParams(p)
	}
	return p
}

// gossipTracer is the router's raw tracer; it counts consensus-topic drops
// by drop point only while the consensus gossip guard is on.
func (s *Service) gossipTracer() gossipTracer {
	t := gossipTracer{host: s.host}
	if s.gossipGuard != nil {
		t.drops = &s.gossipDrops
	}
	return t
}

// GossipDropCounters returns the consensus-topic drop counters by pubsub
// drop point (all zero while the consensus gossip guard is off).
func (s *Service) GossipDropCounters() GossipDropCounts { return s.gossipDrops.snapshot() }

func pubsubGossipParam() pubsub.GossipSubParams {
	p := pubsub.DefaultGossipSubParams()
	p.D = gossipSubD
	p.Dlo = gossipSubDlo
	p.HeartbeatInterval = gossipSubHeartbeatInterval
	p.HistoryLength = gossipSubMcacheLen
	p.HistoryGossip = gossipSubMcacheGossip
	return p
}

func setPubSubParameters() {
	pubsub.TimeCacheDuration = 550 * gossipSubHeartbeatInterval
}

// convertTopicScores converts libp2p topic score snapshots to the local form.
func convertTopicScores(topicMap map[string]*pubsub.TopicScoreSnapshot) map[string]*peerdata.TopicScoreSnapshot {
	newMap := make(map[string]*peerdata.TopicScoreSnapshot, len(topicMap))
	for t, s := range topicMap {
		if s == nil {
			continue
		}
		newMap[t] = &peerdata.TopicScoreSnapshot{
			TimeInMesh:               uint64(s.TimeInMesh.Milliseconds()),
			FirstMessageDeliveries:   float32(s.FirstMessageDeliveries),
			MeshMessageDeliveries:    float32(s.MeshMessageDeliveries),
			InvalidMessageDeliveries: float32(s.InvalidMessageDeliveries),
		}
	}
	return newMap
}

// ExtractGossipDigest extracts the fork digest from a gossip topic string.
// Topics follow the format /n42/{fork-digest}/{topic} and this method
// extracts the fork digest as a 4-byte array.
func ExtractGossipDigest(topic string) ([4]byte, error) {
	if len(topic) < len(gossipTopicPrefix)+1 || topic[:len(gossipTopicPrefix)] != gossipTopicPrefix {
		return [4]byte{}, errInvalidTopic
	}
	start := len(gossipTopicPrefix)
	end := strings.Index(topic[start:], "/")
	if end == -1 {
		return [4]byte{}, errInvalidTopic
	}
	end += start

	digest, err := hex.DecodeString(topic[start:end])
	if err != nil {
		return [4]byte{}, err
	}
	if len(digest) != digestLength {
		return [4]byte{}, errors.Errorf("invalid digest length wanted %d but got %d", digestLength, len(digest))
	}
	return utils.ToBytes4(digest), nil
}

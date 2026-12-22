// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"time"

	"github.com/n42blockchain/N42/internal/metrics/prometheus"
	"github.com/n42blockchain/N42/log"
)

// A validator with no peer on the consensus topic neither votes nor learns
// that others commit: nodes without a key take blocks and Decides, but do not
// relay consensus messages. Its peer count is above zero and its head still
// moves by block gossip, so nothing else tells an operator.
const (
	consensusPeersPoll = 5 * time.Second
	// consensusPeersAlarm: a restart of the whole committee or of the network
	// link stays below it. Past it the error repeats every interval.
	consensusPeersAlarm  = time.Minute
	consensusPeersRepeat = 3 * time.Minute
)

// metricConsensusPeers is the number of peers subscribed to the consensus
// topic. A healthy validator has at least one.
var metricConsensusPeers = prometheus.GetOrCreateCounter("hotstuff_consensus_peers", true)

// consensusPeersWatch is the state of checkConsensusPeers, used by one
// goroutine.
type consensusPeersWatch struct {
	since   time.Time // zero: a peer was there at the last look
	alarmed time.Time
}

// check records the peer count and reports whether an alarm was raised.
func (w *consensusPeersWatch) check(peers int, now time.Time) bool {
	metricConsensusPeers.Set(uint64(max(peers, 0)))
	if peers > 0 {
		if !w.alarmed.IsZero() {
			log.Info("hotstuff: consensus peers are back", "peers", peers, "after", now.Sub(w.since).Round(time.Second).String())
		}
		*w = consensusPeersWatch{}
		return false
	}
	if w.since.IsZero() {
		w.since = now
	}
	if now.Sub(w.since) < consensusPeersAlarm || !w.alarmed.IsZero() && now.Sub(w.alarmed) < consensusPeersRepeat {
		return false
	}
	w.alarmed = now
	log.Error("hotstuff: NO CONSENSUS PEERS: no connected peer takes part in consensus, so this validator's votes reach nobody "+
		"and it does not follow the views. Nodes without a validator key do not relay consensus messages. "+
		"Operator action: connect it to other validators.", "for", now.Sub(w.since).Round(time.Second).String())
	return true
}

// startConsensusPeersWatch watches the consensus topic of a validator that has
// others to talk to.
func (s *Service) startConsensusPeersWatch() {
	counter, ok := s.p2p.(TopicPeerCounter)
	ce := s.engine.Engine()
	if !ok || ce == nil || ce.CurrentValidatorSet().Len() < 2 {
		return
	}
	topic := s.gossipTopic + s.p2p.Encoding().ProtocolSuffix()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		var w consensusPeersWatch
		t := time.NewTicker(consensusPeersPoll)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case now := <-t.C:
				w.check(counter.TopicPeerCount(topic), now)
			}
		}
	}()
}

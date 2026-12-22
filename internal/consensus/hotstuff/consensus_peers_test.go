// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	prometheus "github.com/n42blockchain/N42/common/metrics"
)

// No peer on the consensus topic: silent for a minute, then an error that
// repeats, and a fresh minute after a peer came back.
func TestNoConsensusPeersAlarm(t *testing.T) {
	var w consensusPeersWatch
	t0 := time.Unix(1_000_000, 0)
	for _, tc := range []struct {
		after time.Duration
		peers int
		alarm bool
	}{
		{0, 3, false},
		{5 * time.Second, 0, false},
		{60 * time.Second, 0, false},
		{65 * time.Second, 0, true},
		{70 * time.Second, 0, false},
		{244 * time.Second, 0, false},
		{245 * time.Second, 0, true},
		{250 * time.Second, 1, false},
		{255 * time.Second, 0, false},
		{310 * time.Second, 0, false},
		{315 * time.Second, 0, true},
	} {
		if got := w.check(tc.peers, t0.Add(tc.after)); got != tc.alarm {
			t.Fatalf("after %v with %d peers: alarm %v, want %v", tc.after, tc.peers, got, tc.alarm)
		}
		if got := metricConsensusPeers().Get(); got != uint64(tc.peers) {
			t.Fatalf("gauge %d, want %d", got, tc.peers)
		}
	}
}

// The watch asks about the topic the service publishes on, its gauge is in the
// registry the node serves, and it stays off for a node that is no member.
func TestConsensusPeersWatchWiring(t *testing.T) {
	for _, member := range []bool{true, false} {
		transport := &countingP2P{}
		transport.peers.Store(3)
		s, e, _, _, _ := am42StartService(t, transport, true, true)
		if !member {
			e.mu.Lock()
			e.myIndex = NonMemberIndex
			e.mu.Unlock()
		}
		metricConsensusPeers().Set(77)
		s.startConsensusPeersWatch(time.Millisecond)
		want := s.gossipTopic + s.p2p.Encoding().ProtocolSuffix()
		asked := func() bool { _, ok := transport.topics.Load(want); return ok }
		if member {
			for end := time.Now().Add(10 * time.Second); metricConsensusPeers().Get() != 3; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("gauge %d, topic %s asked %v", metricConsensusPeers().Get(), want, asked())
				}
			}
			if !asked() || prometheus.DefaultRegistry.Get("hotstuff_consensus_peers") == nil {
				t.Fatal("wrong topic, or the gauge is not in the served registry")
			}
		} else {
			time.Sleep(50 * time.Millisecond)
			if asked() || metricConsensusPeers().Get() != 77 {
				t.Fatal("a node that is no member was watched")
			}
		}
		s.cancel()
		s.wg.Wait()
	}
}

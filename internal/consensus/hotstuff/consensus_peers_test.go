// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"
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
		if got := metricConsensusPeers.Get(); got != uint64(tc.peers) {
			t.Fatalf("gauge %d, want %d", got, tc.peers)
		}
	}
}

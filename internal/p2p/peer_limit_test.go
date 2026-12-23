// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// limitConnected waits up to d for a connection that s keeps to pid.
func limitConnected(s *Service, pid peer.ID, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if s.host.Network().Connectedness(pid) == network.Connected {
			return true
		}
	}
	return false
}

// Strangers fill every inbound slot of a node (default limit 5 and 10 above
// it). A configured static peer still gets in, over real connections; one more
// stranger does not, neither while the static peer is missing nor afterwards.
func TestStaticPeerGetsInAtTheInboundLimit(t *testing.T) {
	const strangers = 15
	static, late := alLive(t, nil), alLive(t, nil)
	s := alLive(t, func(s *Service) {
		s.cfg.MaxPeers = 5
		s.protectedPeers[static.host.ID()] = struct{}{} // --p2p.peer, as NewService fills it
	})
	for range strangers {
		c := alLive(t, nil)
		if err := alConnect(c, s); err != nil {
			t.Fatal(err)
		}
		if !limitConnected(s, c.host.ID(), 5*time.Second) {
			t.Fatal("a stranger below the limit was refused")
		}
	}
	if !s.isPeerAtLimit(true) {
		t.Fatalf("%d peers connected and not at the limit", len(s.host.Network().Peers()))
	}

	refused := func(when string) {
		_ = alConnect(late, s) // the dialler may learn of the refusal later
		if limitConnected(s, late.host.ID(), 500*time.Millisecond) {
			t.Fatalf("a stranger above the limit got in %s", when)
		}
	}
	refused("while the static peer is missing")
	if err := alConnect(static, s); err != nil {
		t.Fatalf("static peer refused at the limit: %v", err)
	}
	if !limitConnected(s, static.host.ID(), 5*time.Second) {
		t.Fatal("static peer not connected at the limit")
	}
	if s.missesProtectedPeer() {
		t.Fatal("static peer counted as missing")
	}
	refused("after the static peer")
	if got := len(s.host.Network().Peers()); got != strangers+1 {
		t.Fatalf("%d peers, want %d", got, strangers+1)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/p2p/peers"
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
	// Nobody to wait for: refused again before the handshake.
	for _, c := range s.host.Network().Conns() {
		if s.InterceptAccept(c) {
			t.Fatal("a handshake is still allowed at the limit")
		}
		break
	}
	refused("after the static peer")
	if got := len(s.host.Network().Peers()); got != strangers+1 {
		t.Fatalf("%d peers, want %d", got, strangers+1)
	}
}

// The peers of --p2p.peer, and only they, are exempt from the limit and safe
// from the connection manager, which otherwise closes them first when
// strangers hold many connections with more streams.
func TestStaticPeersAreProtectedFromTrimming(t *testing.T) {
	static, stranger := alLive(t, nil), alLive(t, nil)
	dir := t.TempDir()
	s, err := NewService(context.Background(), types.Hash{0x94}, &conf.P2PConfig{
		DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 5, NoDiscovery: true,
		StaticPeers: []string{"/ip4/127.0.0.1/tcp/1/p2p/" + static.host.ID().String()},
	}, conf.NodeConfig{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.host.Close() })
	for pid, want := range map[peer.ID]bool{static.host.ID(): true, stranger.host.ID(): false} {
		if s.isProtectedPeer(pid) != want || s.host.ConnManager().IsProtected(pid, "") != want {
			t.Fatalf("static %v: exempt %v, protected %v", want, s.isProtectedPeer(pid), s.host.ConnManager().IsProtected(pid, ""))
		}
	}
}

// Members of --consensus.member-peers are kept like the peers of --p2p.peer:
// over the peer limit others are let go, however the member's entry is written.
// Those of --p2p.allow-peers are kept as well, without a member's other rights.
func TestListedMembersAreKeptOverThePeerLimit(t *testing.T) {
	first, second, third, allowed, stranger := alLive(t, nil), alLive(t, nil), alLive(t, nil), alLive(t, nil), alLive(t, nil)
	dir := t.TempDir()
	s, err := NewService(context.Background(), types.Hash{0x94}, &conf.P2PConfig{
		DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 1, NoDiscovery: true,
		AllowPeers: []string{allowed.host.ID().String()},
	}, conf.NodeConfig{DataDir: dir, ConsensusMemberPeers: []string{
		"0=" + first.host.ID().String() + ", " + second.host.ID().String(),
		"2=/ip4/127.0.0.1/tcp/1/p2p/" + third.host.ID().String(), "not a peer id",
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.host.Close() })
	for _, c := range []*Service{first, second, third, allowed, stranger} {
		pid, member := c.host.ID(), c != stranger && c != allowed
		if s.isProtectedPeer(pid) != member || s.host.ConnManager().IsProtected(pid, "") != (c != stranger) {
			t.Errorf("member %v: exempt %v, protected %v", member, s.isProtectedPeer(pid), s.host.ConnManager().IsProtected(pid, ""))
		}
		s.peers.Add(nil, pid, nil, network.DirInbound)
		s.peers.SetConnectionState(pid, peers.PeerConnected)
	}
	if got := s.peers.PeersToPrune(); len(got) != 1 || got[0] != stranger.host.ID() {
		t.Errorf("to let go: %v, want only the stranger %v", got, stranger.host.ID())
	}
	if len(s.protectedPeers) != 0 {
		t.Error("a member without --p2p.peer counts as one this node can dial")
	}
}

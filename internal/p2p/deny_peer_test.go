// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
)

// A denied peer is refused by the gater in both directions until its deny
// period ends; a zero period denies nothing.
func TestDenyPeerFor(t *testing.T) {
	s := &Service{}
	pid := peer.ID("flooder")
	s.DenyPeerFor(pid, 0)
	if s.isDenied(pid) {
		t.Fatal("zero deny period denied the peer")
	}
	s.DenyPeerFor(pid, time.Minute)
	if !s.isDenied(pid) {
		t.Fatal("peer not denied")
	}
	addr := multiaddr.StringCast("/ip4/10.0.0.9/tcp/61016")
	if s.InterceptPeerDial(pid) || s.InterceptAddrDial(pid, addr) {
		t.Fatal("dial to a denied peer allowed")
	}
	if s.InterceptSecured(network.DirInbound, pid, nil) || s.InterceptSecured(network.DirOutbound, pid, nil) {
		t.Fatal("secured connection with a denied peer allowed")
	}
	s.deniedPeers.Store(pid, time.Now().Add(-time.Second))
	if s.isDenied(pid) {
		t.Fatal("expired deny still refuses")
	}
	if _, ok := s.deniedPeers.Load(pid); ok {
		t.Fatal("expired deny entry kept")
	}
}

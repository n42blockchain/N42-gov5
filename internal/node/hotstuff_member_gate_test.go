// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/p2p"
)

// The consensus member gate reaches the transport through the adapter: it
// needs PeerID (own messages), Disconnect and DenyPeerFor.
var _ interface {
	PeerID() peer.ID
	Disconnect(peer.ID) error
	DenyPeerFor(peer.ID, time.Duration)
} = (*hotstuffP2PAdapter)(nil)

type denyRecorder struct {
	p2p.P2P
	pid peer.ID
	d   time.Duration
}

func (r *denyRecorder) DenyPeerFor(pid peer.ID, d time.Duration) { r.pid, r.d = pid, d }

func TestHotstuffAdapterForwardsDeny(t *testing.T) {
	rec := &denyRecorder{}
	newHotstuffP2PAdapter(rec).DenyPeerFor("flooder", time.Minute)
	if rec.pid != "flooder" || rec.d != time.Minute {
		t.Fatalf("deny forwarded as %s %v", rec.pid, rec.d)
	}
	// A transport without a deny list: nothing happens, no panic.
	newHotstuffP2PAdapter(struct{ p2p.P2P }{}).DenyPeerFor("flooder", time.Minute)
}

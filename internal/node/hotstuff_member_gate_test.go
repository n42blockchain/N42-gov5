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

// shedRecorder is a P2P service that takes the consensus service's refusal.
type shedRecorder struct {
	p2p.P2P
	topic string
	take  func(peer.ID, []byte) bool
}

func (r *shedRecorder) SetConsensusShed(topic string, take func(peer.ID, []byte) bool) {
	r.topic, r.take = topic, take
}

// The refusal must reach the router through the adapter: the consensus service
// only sees the adapter.
func TestAdapterForwardsConsensusShed(t *testing.T) {
	rec := &shedRecorder{}
	newHotstuffP2PAdapter(rec).SetConsensusShed("topic", func(id peer.ID, _ []byte) bool { return id == "flooder" })
	if rec.topic != "topic" || rec.take == nil || !rec.take("flooder", nil) || rec.take("member", nil) {
		t.Fatalf("not forwarded: %q %v", rec.topic, rec.take != nil)
	}
}

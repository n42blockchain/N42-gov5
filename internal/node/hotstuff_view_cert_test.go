// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
)

// The p2p caps equal hotstuff's body layout caps.
func TestViewCertCapsAgree(t *testing.T) {
	if p2p.ViewCertResponseCap != hotstuff.ViewCertBodyCap || p2p.ViewCertRequestBytes != hotstuff.ViewCertRequestSize {
		t.Fatalf("p2p caps %d/%d, hotstuff %d/%d", p2p.ViewCertResponseCap, p2p.ViewCertRequestBytes,
			hotstuff.ViewCertBodyCap, hotstuff.ViewCertRequestSize)
	}
}

// A request crosses a real libp2p pair: a body, RESOURCE_UNAVAILABLE (nil,
// no error), and a refusal (no reply, an error).
func TestHotstuffAdapterViewCertRoundTrip(t *testing.T) {
	a, b := hotstuffAdapterLiveServices(t)
	if peers := a.ViewCertPeers(); len(peers) != 1 || peers[0] != b.Host().ID() {
		t.Fatalf("peers %v", peers)
	}
	body := []byte("a view cert body")
	var gotView uint64
	var gotFrom peer.ID
	b.ServeViewCerts(func(view uint64, from peer.ID) ([]byte, bool) {
		gotView, gotFrom = view, from
		return body, true
	})
	got, err := a.RequestViewCert(context.Background(), b.Host().ID(), 1234, 5*time.Second)
	if err != nil || string(got) != string(body) {
		t.Fatalf("reply %q %v", got, err)
	}
	if gotView != 1234 || gotFrom != a.Host().ID() {
		t.Fatalf("server saw view %d from %s", gotView, gotFrom)
	}

	b.ServeViewCerts(func(uint64, peer.ID) ([]byte, bool) { return nil, true })
	if got, err := a.RequestViewCert(context.Background(), b.Host().ID(), 1, 5*time.Second); err != nil || got != nil {
		t.Fatalf("unavailable: %q %v", got, err)
	}

	b.ServeViewCerts(func(uint64, peer.ID) ([]byte, bool) { return nil, false })
	if got, err := a.RequestViewCert(context.Background(), b.Host().ID(), 1, 2*time.Second); err == nil {
		t.Fatalf("a refused request replied %q", got)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"context"
	"testing"
	"time"

	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
)

// How fast a disconnected static peer comes back: both ends of a static
// link watch each other (Start: peersToWatch += StaticPeers) and
// ensurePeerConnections, run every ttfbTimeout (10 s), redials a watched
// peer with no connection. So a member the consensus member gate
// disconnects (never denied) is back within one tick of either side, at
// most 10 s; a denied non-member is refused by the gater on that redial.
func TestStaticPeerRedialAfterDisconnect(t *testing.T) {
	if ttfbTimeout != 10*time.Second {
		t.Fatalf("watch tick %v, the documented redial bound is 10 s", ttfbTimeout)
	}
	mn, err := mocknet.FullMeshLinked(2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mn.Close() })
	a, b := mn.Hosts()[0], mn.Hosts()[1]
	bAddr := b.Addrs()[0].String() + "/p2p/" + b.ID().String()
	ctx := context.Background()
	ensurePeerConnections(ctx, a, bAddr)
	if len(a.Network().ConnsToPeer(b.ID())) == 0 {
		t.Fatal("first dial failed")
	}
	if err := a.Network().ClosePeer(b.ID()); err != nil {
		t.Fatal(err)
	}
	if len(a.Network().ConnsToPeer(b.ID())) != 0 {
		t.Fatal("still connected after the disconnect")
	}
	// One watch tick later.
	ensurePeerConnections(ctx, a, bAddr)
	if len(a.Network().ConnsToPeer(b.ID())) == 0 {
		t.Fatal("watched static peer not redialled")
	}
}

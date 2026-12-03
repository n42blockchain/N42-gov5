// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
)

// The p2p caps equal hotstuff's body layout caps.
func TestViewReportCapsAgree(t *testing.T) {
	if p2p.ViewReportResponseCap != hotstuff.ViewReportBodyCap || p2p.ViewReportRequestBytes != hotstuff.ViewReportRequestSize {
		t.Fatalf("p2p caps %d/%d, hotstuff %d/%d", p2p.ViewReportResponseCap, p2p.ViewReportRequestBytes,
			hotstuff.ViewReportBodyCap, hotstuff.ViewReportRequestSize)
	}
}

// A request crosses a real libp2p pair: B serves, A collects the reply; a
// refusal (no body) is a no-reply.
func TestHotstuffAdapterViewReportRoundTrip(t *testing.T) {
	a, b := hotstuffAdapterLiveServices(t)
	body := []byte("a view report body")
	var gotNonce types.Hash
	var gotFrom peer.ID
	b.ServeViewReports(func(nonce types.Hash, from peer.ID) ([]byte, bool) {
		gotNonce, gotFrom = nonce, from
		return body, true
	})
	nonce := types.Hash{0x42, 0x01}
	var replies []hotstuff.ViewReportReply
	for r := range a.RequestViewReports(context.Background(), nonce, 5*time.Second) {
		replies = append(replies, r)
	}
	if len(replies) != 1 || string(replies[0].Body) != string(body) || replies[0].From != b.Host().ID() {
		t.Fatalf("replies %+v", replies)
	}
	if gotNonce != nonce || gotFrom != a.Host().ID() {
		t.Fatalf("server saw nonce %x from %s", gotNonce, gotFrom)
	}

	b.ServeViewReports(func(types.Hash, peer.ID) ([]byte, bool) { return nil, false })
	n := 0
	for range a.RequestViewReports(context.Background(), nonce, 2*time.Second) {
		n++
	}
	if n != 0 {
		t.Fatalf("a refused request delivered %d replies", n)
	}
}

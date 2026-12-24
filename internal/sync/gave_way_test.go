// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"fmt"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
)

// A block that gave way is fetched as soon as a certificate names it, whether the
// certificate comes before the block or after it. A proposal fetches nothing
// here: the engine asks for that block itself.
func TestGaveWayFetchedWhenCertified(t *testing.T) {
	for _, first := range []string{"block", "certificate"} {
		t.Run(first, func(t *testing.T) {
			x := newBoundNet(t)
			b := family(1)[0]
			x.view(10, b)
			x.serve(b)
			if first == "certificate" {
				x.n.certify(b)
			}
			x.s.noteGaveWay("a peer", b.Hash())
			if first == "block" {
				x.n.name(b) // by a proposal
				settle()
				require.False(t, x.has(b))
				x.n.certify(b)
			}
			x.wait("the certified block", func() bool { return x.has(b) })
			require.True(t, x.s.gaveWay.empty())
		})
	}
}

// The table is bounded by peer, and other peers don't push out what a member's
// blocks left in it.
func TestGaveWayBounded(t *testing.T) {
	var g gaveWay
	all := func() int { return len(g.list()) }
	hash := func(i int) types.Hash { return types.Hash{byte(i), byte(i >> 8), byte(i >> 16), 1} }
	for i := range 100 {
		g.add("a member", true, hash(i))
		g.add("a member", true, hash(i))
	}
	require.Equal(t, maxGaveWayPerPeer, all())
	require.Contains(t, g.list(), hash(99))
	for i := range 5000 {
		g.add(peer.ID(fmt.Sprint("peer ", i%1000)), false, hash(1000+i))
	}
	require.LessOrEqual(t, all(), maxGaveWayPerPeer*(1+maxGaveWayOthers))
	require.Contains(t, g.list(), hash(99))
	require.Equal(t, []types.Hash{hash(99)}, g.take(func(h types.Hash) bool { return h == hash(99) }))
	require.NotContains(t, g.list(), hash(99))
	left := all()
	require.Len(t, g.take(func(types.Hash) bool { return true }), left)
	require.True(t, g.empty())
}

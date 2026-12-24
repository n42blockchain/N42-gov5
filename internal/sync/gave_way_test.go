// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"fmt"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/rlp"
)

// A block that gave way is fetched as soon as a certificate names it, whether the
// certificate comes before the block or after it. A proposal of a view that is over
// fetches nothing.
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
			x.s.noteGaveWay("a peer", b.Hash(), true)
			if first == "block" {
				x.n.proposed = map[types.Hash]uint64{b.Hash(): 9}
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

// A block that gives way after its proposal is fetched for it, at a bounded rate; not when its
// view is too far ahead, and not while its leader's push runs.
func TestGaveWayFetchedAfterItsProposal(t *testing.T) {
	x := newBoundNet(t)
	x.s.cfg.initialSync = syncUFakeChecker{}
	g := &gossipGate{t: t, s: x.s, names: x.n}
	bs := family(4)
	x.view(10, bs...)
	x.n.name(bs[0])
	x.serve(bs[0])
	fill := func(lane blockLane) (leave func()) {
		var places []*sealPlace
		for range maxGossipSealWaiting {
			place, ok := x.s.gossipSeals.enter(laneKey{"a peer", lane})
			require.True(t, ok)
			places = append(places, place)
		}
		return func() {
			for _, p := range places {
				p.leave()
			}
		}
	}
	send := func(b *block.Block) pubsub.ValidationResult {
		enc, err := rlp.EncodeToBytes(b)
		require.NoError(t, err)
		return g.sendRaw("a peer", enc)
	}
	leave := fill(laneTopic)
	require.Equal(t, pubsub.ValidationIgnore, send(bs[0]))
	x.wait("the proposed block, from the topic", func() bool { return x.has(bs[0]) })

	x.n.name(bs[1]) // nobody has it
	for len(x.asked) > 0 {
		<-x.asked
	}
	for range 3 { // one request, and another after firstFetchRetry
		require.Equal(t, pubsub.ValidationIgnore, send(bs[1]))
		time.Sleep(firstFetchRetry / 2)
	}
	require.Len(t, x.asked, 2)
	leave()
	x.serve(bs[1])
	x.wait("the second proposed block", func() bool { return x.has(bs[1]) })
	drain(x.asked)

	x.n.name(bs[2])
	x.serve(bs[2])
	x.view(1000, bs[2])
	require.Equal(t, pubsub.ValidationIgnore, send(bs[2]))
	settle()
	require.False(t, x.has(bs[2]), "too far ahead for a proposal")
	require.Empty(t, x.asked)

	x.n.name(bs[3])
	x.serve(bs[3])
	push := &bodyCharge{pid: "leader", hash: bs[3].Hash(), pot: potLeader}
	require.True(t, x.s.bodies.take(push, 1000, x.s.bodyFacts()))
	leave = fill(lanePush)
	defer leave()
	require.ErrorIs(t, pushCheck(x.s, "a peer", bs[3].Header().(*block.Header)), errHeaderNotTaken)
	settle()
	require.False(t, x.has(bs[3]), "its leader sends it")
	x.s.bodyDone(push)
	require.ErrorIs(t, pushCheck(x.s, "a peer", bs[3].Header().(*block.Header)), errHeaderNotTaken)
	x.wait("the proposed block, by push", func() bool { return x.has(bs[3]) })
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

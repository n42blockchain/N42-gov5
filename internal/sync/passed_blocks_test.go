// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"

	"github.com/holiman/uint256"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/rlp"
)

// ofView makes the i-th header of view, by the leader of the view.
func (g *gossipGate) ofView(view uint64, i int) *block.Header {
	h := block.CopyHeader(g.header(view, gossipGateGas))
	h.GasUsed = uint64(i)
	h = block.CopyHeader(h)
	g.names.mu.Lock()
	defer g.names.mu.Unlock()
	g.names.views[h.Hash()] = view
	return h
}

// The topic passes on two blocks of a header view. Only those that passed every
// check count, and each once. The next one is ignored, with one line per view.
func TestTwoBlocksPerView(t *testing.T) {
	g := newGossipGate(t)
	pid, other := peer.ID("a peer"), peer.ID("another peer")
	const line = "more blocks for one view than the topic passes on"

	badSeal, badBody := g.ofView(5, 1), g.ofView(5, 2)
	g.names.badSeal[badSeal.Hash()] = true
	wrong, err := rlp.EncodeToBytes([]interface{}{badBody, [][]byte{}, []*block.Verify{}, []*block.Reward{{Amount: uint256.NewInt(1)}}})
	require.NoError(t, err)
	require.Empty(t, testlog.Lines(t, line, func() {
		require.Equal(t, pubsub.ValidationReject, g.send(pid, badSeal))
		require.Equal(t, pubsub.ValidationReject, g.sendRaw(pid, wrong))
		require.Equal(t, pubsub.ValidationAccept, g.send(pid, g.ofView(5, 3)))
		require.Equal(t, pubsub.ValidationIgnore, g.send(other, g.ofView(5, 3)))
		require.Equal(t, pubsub.ValidationAccept, g.send(pid, g.ofView(5, 4)))
	}))
	// A header with a wrong seal gets no line.
	forged := g.ofView(5, 5)
	g.names.badSeal[forged.Hash()] = true
	require.Empty(t, testlog.Lines(t, line, func() {
		require.Equal(t, pubsub.ValidationReject, g.send(pid, forged))
	}))
	third := g.ofView(5, 6)
	require.Len(t, testlog.Lines(t, line, func() {
		require.Equal(t, pubsub.ValidationIgnore, g.send(pid, third))
		require.Equal(t, pubsub.ValidationIgnore, g.send(other, third))
		require.Equal(t, pubsub.ValidationIgnore, g.send(other, g.ofView(5, 7)))
	}), 1)
	require.Contains(t, g.s.gaveWay.list(), third.Hash())
	require.False(t, g.s.hasBadBlock(third.Hash()))
	// By push it is taken, and other views have places of their own.
	require.NoError(t, pushCheck(g.s, pid, third))
	require.Equal(t, pubsub.ValidationAccept, g.send(pid, g.ofView(6, 1)))
}

// The third block of a view is fetched by hash once it is certified.
func TestThirdBlockOfAViewFetched(t *testing.T) {
	x := newBoundNet(t)
	bs := family(3)
	x.view(10, bs...)
	x.s.cfg.initialSync = syncUFakeChecker{}
	g := &gossipGate{t: t, s: x.s, names: x.n}
	for i, b := range bs {
		enc, err := rlp.EncodeToBytes(b)
		require.NoError(t, err)
		want := pubsub.ValidationAccept
		if i == maxPassedPerView {
			want = pubsub.ValidationIgnore
		}
		require.Equal(t, want, g.sendRaw("a peer", enc))
	}
	third := bs[maxPassedPerView]
	x.serve(third)
	settle()
	require.False(t, x.has(third))
	x.n.certify(third)
	x.wait("the third block", func() bool { return x.has(third) })
}

// The table holds the views of the window. One that has no room for the lowest
// views passes none of them on again.
func TestPassedBlocksBounded(t *testing.T) {
	var p passedBlocks
	at := func(view, low uint64) *unaskedHeader {
		return &unaskedHeader{view: view, low: low, hash: types.Hash{byte(view), byte(view >> 8), byte(view >> 16)}}
	}
	for v := uint64(1); v <= 100; v++ {
		require.Equal(t, passNew, p.pass(at(v, v-min(v, 16))))
	}
	require.Len(t, p.views, 17)
	require.Equal(t, passAgain, p.pass(at(84, 84)))
	for v := uint64(101); v <= 100+2*maxPassedViews; v++ {
		require.Equal(t, passNew, p.pass(at(v, 0)))
		require.LessOrEqual(t, len(p.views), maxPassedViews)
	}
	require.Equal(t, passStale, p.pass(at(84, 0)))
	require.Equal(t, passStale, p.state(at(101, 0)))
	require.Equal(t, passAgain, p.state(at(100+2*maxPassedViews, 0)))
}

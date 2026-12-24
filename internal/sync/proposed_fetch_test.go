// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/peers"
)

// connect adds a peer that answers requests by hash with serve.
func (x *boundNet) connect(serve func(network.Stream)) peer.ID {
	x.t.Helper()
	_, rp := gateService(x.t, gateChain{}, nil)
	rp.SetStreamHandler(p2p.RPCBlockByHashTopicV1+rp.Encoding().ProtocolSuffix(), serve)
	fp := x.s.cfg.p2p.(*fakeP2P)
	ai := peer.AddrInfo{ID: rp.realHost.ID(), Addrs: rp.realHost.Addrs()}
	require.NoError(x.t, fp.realHost.Connect(context.Background(), ai))
	fp.peerStatus.Add(nil, ai.ID, ai.Addrs[0], network.DirOutbound)
	fp.peerStatus.SetConnectionState(ai.ID, peers.PeerConnected)
	return ai.ID
}

// halfOf answers with the first half of b and then nothing until the reader ends it.
func halfOf(t *testing.T, b *block.Block, size int, began, ended chan struct{}) func(network.Stream) {
	var wire bytes.Buffer
	require.NoError(t, writeEncodedBlockChunk(&wire, types.Hash{}, b, filledBlock(t, b, size)))
	return func(st network.Stream) {
		defer func() { _ = st.Reset() }()
		var hash types.Hash
		_, _ = st.Read(hash[:])
		_, _ = st.Write(wire.Bytes()[:wire.Len()/2])
		began <- struct{}{}
		_, _ = st.Read(hash[:]) // until the reader ends it
		ended <- struct{}{}
	}
}

func drain(c chan types.Hash) {
	for len(c) > 0 {
		<-c
	}
}

// The block of a proposal that nobody has at the first request is asked for again
// until somebody does.
func TestProposedBlockAskedForAgain(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	x.n.quietly(b, false)
	x.s.noteGaveWay("a peer", b.Hash(), true)
	x.wait("the first request", func() bool { return len(x.asked) == 1 })
	settle()
	x.serve(b)
	x.wait("the proposed block", func() bool { return x.has(b) })
	settle()
	require.LessOrEqual(t, len(x.asked), 4)
}

// The requests end with the view of the proposal, and with a certificate, which
// brings the block by its own road.
func TestProposedBlockRequestsEnd(t *testing.T) {
	x := newBoundNet(t)
	bs := family(2)
	x.view(10, bs...)
	x.n.quietly(bs[0], false)
	x.n.proposed = map[types.Hash]uint64{bs[0].Hash(): 10}
	x.s.fetchNamed(bs[0].Hash()) // as the gate does for one it dropped
	x.wait("the first request", func() bool { return len(x.asked) == 1 })
	x.n.enter(11, 23)
	x.wait("the end", func() bool {
		p := x.s.gaveWay.startFetch(bs[0].Hash())
		if p != nil {
			x.s.gaveWay.stopFetch(p)
		}
		return p != nil
	})
	drain(x.asked)
	time.Sleep(3 * firstFetchRetry)
	require.Empty(t, x.asked)
	x.serve(bs[0])
	x.n.certify(bs[0])
	x.wait("the certified block", func() bool { return x.has(bs[0]) })
}

// A block with a header view above that of the proposal isn't taken for it.
func TestProposedBlockOfALaterView(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(12, b)
	x.n.quietly(b, false)
	x.serve(b)
	x.s.noteGaveWay("a peer", b.Hash(), true)
	x.wait("the first request", func() bool { return len(x.asked) == 1 })
	settle()
	require.False(t, x.has(b))
}

// A peer that is still sending isn't asked again, the others are; the first right
// copy ends its transfer.
func TestRightCopyEndsTheOthers(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	x.n.quietly(b, false)
	began, ended := make(chan struct{}, 10), make(chan struct{}, 10)
	x.connect(halfOf(t, b, 900<<10, began, ended))
	x.s.noteGaveWay("a peer", b.Hash(), true)
	<-began
	x.wait("the second request", func() bool { return len(x.asked) >= 2 })
	require.Empty(t, began, "asked while it sends")
	require.Empty(t, ended)
	x.serve(b)
	x.wait("the proposed block", func() bool { return x.has(b) })
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the other transfer goes on")
	}
}

// The copies of a fetched block count in the bound of all pots. When there is no room
// one transfer goes on and the others wait; one that doesn't get on gives its place
// to them.
func TestCopiesOfAFetchedBlock(t *testing.T) {
	const full = 900 << 10
	x := newBoundNet(t)
	x.s.bodies.size, x.s.bodies.total = full, 1000
	b := family(1)[0]
	x.view(10, b)
	x.n.quietly(b, true)
	began, ended := make(chan struct{}, 10), make(chan struct{}, 10)
	for range 3 {
		x.connect(halfOf(t, b, full, began, ended))
	}
	other := bodyCharge{pid: "a peer", hash: types.Hash{1}}
	require.False(t, x.s.bodies.take(&other, full, x.s.bodyFacts()))
	f := x.s.fetchOf()
	x.s.requestByHash(b.Hash(), anyView, nil, f)
	charges := func() (n int) {
		x.s.bodies.mu.Lock()
		defer x.s.bodies.mu.Unlock()
		return len(x.s.bodies.charges)
	}
	x.wait("one transfer", func() bool { return charges() == 1 })
	settle()
	require.Equal(t, 1, charges(), "the others wait")
	require.False(t, x.s.bodies.take(&other, 1000, x.s.bodyFacts()), "it counts")

	// The peer that has the block gets the place when the others had their time.
	x.serve(b)
	x.wait("the transfers that ended", func() bool { return len(ended) >= 1 })
	drain(x.asked)
	x.s.requestByHash(b.Hash(), anyView, nil, f)
	require.Eventually(t, func() bool { return x.has(b) }, 10*time.Second, 5*time.Millisecond)
	f.release()
	x.wait("the end", func() bool { return charges() == 0 })
}

// A peer that began to send the block and didn't finish is asked after the others.
func TestLatePeerAskedLast(t *testing.T) {
	f := newBodyFetch(context.Background())
	require.True(t, f.ask("late"))
	require.False(t, f.ask("late"))
	f.answered("late")
	f.late["late"] = 1
	start := time.Now()
	require.True(t, f.turn("another"))
	require.Less(t, time.Since(start), lateAskDelay)
	require.True(t, f.turn("late"))
	require.GreaterOrEqual(t, time.Since(start), lateAskDelay)

	// Of two that wait for room it is the second.
	x := newBoundNet(t)
	x.s.bodies.total = 1
	charge := func(pid peer.ID) chan *bodyCharge {
		got := make(chan *bodyCharge, 1)
		go func() {
			c, _ := x.s.chargeFetched(f, pid, types.Hash{1}, 1000, func() {})
			got <- c
		}()
		return got
	}
	holder := <-charge("holder")
	late := charge("late")
	time.Sleep(2 * fetchRoomRetry)
	another := charge("another")
	time.Sleep(2 * fetchRoomRetry)
	require.Empty(t, late)
	require.Empty(t, another)
	x.s.bodyDone(holder)
	holder = <-another
	require.Empty(t, late)
	x.s.bodyDone(holder)
	require.NotNil(t, <-late)

	f.found()
	require.False(t, f.turn("late"))
	f.release()
	require.Zero(t, f.refs)
}

// A block that gave way before a proposal named it is asked for again too, until
// somebody has it.
func TestGaveWayThenProposed(t *testing.T) {
	x := newBoundNet(t)
	bs := family(2)
	x.view(10, bs...)
	x.s.noteGaveWay("a peer", bs[0].Hash(), true)
	x.n.proposed = map[types.Hash]uint64{bs[1].Hash(): 9} // its view is over
	x.s.noteGaveWay("a peer", bs[1].Hash(), true)
	x.n.changed()
	settle()
	require.Empty(t, x.asked)
	x.n.name(bs[0])
	x.wait("the first request", func() bool { return len(x.asked) == 1 })
	settle()
	x.serve(bs[0])
	x.wait("the proposed block", func() bool { return x.has(bs[0]) })
	require.False(t, x.has(bs[1]))
}

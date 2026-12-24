// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/peers"
	"github.com/n42blockchain/N42/lib/rlp"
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
	settle() // it would reach this peer a little later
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
	f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: anyView})
	x.s.askPeers(f)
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
	x.s.askPeers(f)
	require.Eventually(t, func() bool { return x.has(b) }, 10*time.Second, 5*time.Millisecond)
	f.release()
	x.wait("the end", func() bool { return charges() == 0 })
}

// A peer that began to send the block and didn't finish is asked after the others.
func TestLatePeerAskedLast(t *testing.T) {
	f := newBodyFetch(context.Background(), types.Hash{1})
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
			c, _ := x.s.chargeFetched(f, pid, 1000, func() {})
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

// otherBody answers with the header of b and a body that isn't its own.
func otherBody(t *testing.T, b *block.Block, asked *atomic.Int32) func(network.Stream) {
	enc, err := rlp.EncodeToBytes([]interface{}{b.Header(), [][]byte{}, []*block.Verify{}, []*block.Reward{{Amount: uint256.NewInt(1)}}})
	require.NoError(t, err)
	return func(st network.Stream) {
		asked.Add(1)
		var hash types.Hash
		_, _ = st.Read(hash[:])
		_ = writeEncodedBlockChunk(st, types.Hash{}, b, enc)
		_ = st.Close()
	}
}

// The view of a fetched block is compared at its header: one that is too high ends the
// fetch before the body, and no peer is asked for that proposal again. A certificate
// takes the block.
func TestFetchEndsAtTheHeader(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(12, b)
	x.n.quietly(b, false)
	began, ended := make(chan struct{}, 10), make(chan struct{}, 10)
	x.connect(halfOf(t, b, 900<<10, began, ended))
	x.s.noteGaveWay("a peer", b.Hash(), true)
	<-began
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the body is read")
	}
	settle() // the first request may still reach the other peer
	drain(x.asked)
	time.Sleep(4 * firstFetchRetry)
	x.n.changed()
	settle()
	require.Empty(t, began)
	require.Empty(t, x.asked)
	require.Empty(t, x.s.bodies.charges)
	x.serve(b)
	x.n.certify(b)
	x.wait("the certified block", func() bool { return x.has(b) })
}

// A peer that sent a wrong body is asked after the others.
func TestWrongBodyIsLate(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	x.n.quietly(b, false)
	var asked atomic.Int32
	pid := x.connect(otherBody(t, b, &asked))
	f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: 10})
	defer f.release()
	x.s.askPeers(f)
	x.wait("the wrong body", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.late[pid] == 1
	})
	require.False(t, x.has(b))
}

// All that want a block share one fetch: a peer sends it once, and the block is
// imported with the right to switch the branch if one of them has it.
func TestOneFetchOfAHash(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	x.n.quietly(b, false)
	began, ended := make(chan struct{}, 10), make(chan struct{}, 10)
	x.connect(halfOf(t, b, 900<<10, began, ended))
	x.s.fetchPassive(b.Hash(), anyView, 0)
	<-began
	x.s.FetchProposedBlock(b.Hash(), 10)
	x.s.fetchProposed(b.Hash())
	var headers atomic.Int32
	x.s.fetchBlockByHash(b.Hash(), anyView, func(block.IBlock) bool { headers.Add(1); return true })
	settle()
	require.Empty(t, began, "asked while it sends")
	x.serve(b)
	x.wait("the block", func() bool { return x.has(b) })
	require.Equal(t, int32(1), headers.Load())
	x.wait("the end", func() bool {
		x.s.fetches.mu.Lock()
		defer x.s.fetches.mu.Unlock()
		return len(x.s.fetches.by) == 0 && len(ended) == 1
	})
}

// What a road doesn't take for the view of the header, another one may.
func TestRoadsKeepTheirLimits(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(12, b)
	x.n.quietly(b, true)
	f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: 10})
	defer f.release()
	require.ErrorIs(t, x.s.checkFetchedView(f, b.Header().(*block.Header)), errViewTooHigh)
	require.True(t, f.tooHigh())
	g := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: 10})
	defer g.release()
	require.NotSame(t, f, g)
	require.Same(t, g, x.s.joinFetch(b.Hash(), roadPassive, fetchWant{maxView: anyView}))
	defer g.release()
	require.NoError(t, x.s.checkFetchedView(g, b.Header().(*block.Header)))
	x.s.deliverFetched(g, b)
	require.True(t, x.has(b))
}

// Two transfers of a fetch wait for room; a further peer is asked again when one of
// the transfers ended.
func TestTransfersThatWait(t *testing.T) {
	x := newBoundNet(t)
	x.s.bodies.size, x.s.bodies.total = 900<<10, 1000
	b := family(1)[0]
	x.view(10, b)
	x.n.quietly(b, true)
	began, ended := make(chan struct{}, 20), make(chan struct{}, 20)
	for range 5 {
		x.connect(halfOf(t, b, 900<<10, began, ended))
	}
	f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: anyView})
	defer f.release()
	x.s.askPeers(f)
	x.wait("those set aside", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.spare) == 2 && f.wait[fetchTurn{}] == maxFetchWaiting && len(f.open) == 3
	})
	for range 5 {
		<-began
	}
	select {
	case <-began: // one is asked again
	case <-time.After(5 * time.Second):
		t.Fatal("nobody is asked again")
	}
}

// A transfer of a late peer ends at once for a peer that wasn't late, and not before
// its time for another late one.
func TestLateTransferEndsAtOnce(t *testing.T) {
	a := bodyAccount{size: 1000, total: 1}
	facts := bodyFacts{held: func(types.Hash) bool { return false }, exempt: func(*bodyCharge) bool { return false }}
	f, now, ends := newBodyFetch(context.Background(), types.Hash{1}), time.Now(), 0
	charge := func(late bool) *bodyCharge {
		return &bodyCharge{pot: potFetched, fetch: f, late: late, until: now.Add(time.Hour), stop: func() { ends++ }}
	}
	require.True(t, a.takeFetched(charge(true), 1000, now, facts))
	require.False(t, a.takeFetched(charge(true), 1000, now, facts))
	require.Zero(t, ends)
	require.False(t, a.takeFetched(charge(false), 1000, now, facts))
	require.Equal(t, 1, ends)
}

// authorizedChain counts the imports with the right to switch the branch.
type authorizedChain struct {
	*boundChain
	authorized *atomic.Int32
}

func (c authorizedChain) InsertChainAuthorized(bs []block.IBlock) (int, error) {
	c.authorized.Add(1)
	return c.InsertChain(bs)
}

// The block of a shared fetch is imported once, with the right to switch the branch if
// a road has it and its limit admits the block.
func TestRoadsImport(t *testing.T) {
	for _, tc := range []struct {
		engine     uint64 // its limit; 0: it doesn't ask
		authorized int32
	}{{0, 0}, {9, 0}, {10, 1}} {
		x := newBoundNet(t)
		var n atomic.Int32
		x.s.cfg.chain = authorizedChain{x.c, &n}
		b := family(1)[0]
		x.view(10, b)
		x.n.quietly(b, true)
		f := x.s.joinFetch(b.Hash(), roadPassive, fetchWant{maxView: anyView})
		if tc.engine != 0 {
			x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: tc.engine})
			f.release()
		}
		x.s.deliverFetched(f, b)
		x.s.deliverFetched(f, b) // another copy
		f.release()
		require.True(t, x.has(b))
		require.Equal(t, tc.authorized, n.Load())
		require.Equal(t, 1, x.c.inserts[b.Hash()])
	}
}

// A transfer that waited long for its room and breaks off at once isn't late, for its
// peer may have ended the answer by then; one that held the room and didn't go on is.
func TestLateAfterALongWait(t *testing.T) {
	x := newBoundNet(t)
	x.s.bodies.size, x.s.bodies.total = 900<<10, 1000
	b := family(1)[0]
	x.view(10, b)
	x.n.quietly(b, true)
	var wire bytes.Buffer
	require.NoError(t, writeEncodedBlockChunk(&wire, types.Hash{}, b, filledBlock(t, b, 900<<10)))
	f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: anyView})
	defer f.release()
	holder := &bodyCharge{pid: "holder", hash: b.Hash(), pot: potFetched, fetch: f, until: time.Now().Add(time.Hour)}
	require.True(t, x.s.bodies.takeFetched(holder, 900<<10, time.Now(), x.s.bodyFacts()))
	read := func(pid peer.ID, ended chan struct{}) chan *bodyCharge {
		from, to := newFakeStreamPair(pid, "me")
		go func() {
			_, _ = from.Write(wire.Bytes()[:wire.Len()/2])
			<-ended
			_ = from.Reset()
		}()
		out := make(chan *bodyCharge, 1)
		go func() {
			_, charge, err := x.s.readFetchedFrom(f, to, pid, func() { _ = to.Reset() })
			if err == nil {
				t.Error("half a block")
			}
			out <- charge
		}()
		return out
	}
	ended := make(chan struct{})
	close(ended)
	short, long := read("ended the answer", ended), make(chan struct{})
	time.Sleep(longFetchWait + 100*time.Millisecond)
	x.s.bodyDone(holder)
	x.s.bodyDone(<-short)
	require.Zero(t, f.late["ended the answer"])

	holder.until = time.Now().Add(time.Hour)
	require.True(t, x.s.bodies.takeFetched(holder, 900<<10, time.Now(), x.s.bodyFacts()))
	stalls := read("stalls", long)
	time.Sleep(longFetchWait + 100*time.Millisecond)
	x.s.bodyDone(holder)
	time.Sleep(fetchPlaceTime + 100*time.Millisecond)
	close(long)
	x.s.bodyDone(<-stalls)
	require.Equal(t, 1, f.late["stalls"])
}

// When room is short a fetch has a place for the listed members and one for the other
// peers: neither side waits for the other or ends its transfer, and of each side two
// late ones and two that weren't late wait.
func TestPlaceOfEachSide(t *testing.T) {
	x := newBoundNet(t)
	x.s.bodies.size, x.s.bodies.total = 900<<10, 1000
	x.s.SetMemberPeers([]peer.ID{"m1", "m2", "m3", "m4", "m5", "m6", "m7"}, nil)
	f := newBodyFetch(context.Background(), types.Hash{1})
	defer f.release()
	charge := func(pid peer.ID, late bool) chan *bodyCharge {
		if late {
			f.markLate(pid)
		}
		got := make(chan *bodyCharge, 1)
		go func() {
			c, _ := x.s.chargeFetched(f, pid, 900<<10, func() { t.Error(pid, "has to end") })
			got <- c
		}()
		return got
	}
	waits := func(turn fetchTurn) {
		x.wait("those that wait", func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.wait[turn] == maxFetchWaiting
		})
	}
	start := time.Now()
	for i, side := range []string{"s", "m"} {
		member := i == 1
		holder := <-charge(peer.ID(side+"1"), false)
		x.s.bodies.mu.Lock()
		holder.until = time.Now().Add(time.Hour)
		x.s.bodies.mu.Unlock()
		late := []chan *bodyCharge{charge(peer.ID(side+"2"), true), charge(peer.ID(side+"3"), true)}
		waits(fetchTurn{member, true})
		require.Nil(t, <-charge(peer.ID(side+"4"), true))
		fresh := []chan *bodyCharge{charge(peer.ID(side+"5"), false), charge(peer.ID(side+"6"), false)}
		waits(fetchTurn{member, false})
		require.Nil(t, <-charge(peer.ID(side+"7"), false))
		next, ok := f.nextSpare(member)
		require.True(t, ok)
		require.Equal(t, peer.ID(side+"7"), next)
		require.Less(t, time.Since(start), fetchPlaceTime, "nobody's time is over")
		defer func() {
			for range 2 { // the rest of this side, those that weren't late first
				x.s.bodyDone(holder)
				select {
				case holder = <-fresh[0]:
				case holder = <-fresh[1]:
				case <-late[0]:
					t.Error("a late one goes first")
				case <-late[1]:
					t.Error("a late one goes first")
				}
			}
			x.s.bodyDone(holder)
			for range 2 {
				select {
				case c := <-late[0]:
					x.s.bodyDone(c)
				case c := <-late[1]:
					x.s.bodyDone(c)
				}
			}
		}()
	}
}

// filled returns a block of size bytes on parent and its answer by hash.
func filled(t *testing.T, parent block.IBlock, i, size int) (*block.Block, []byte) {
	enc := filledBlock(t, sibling(parent, i), size)
	b := new(block.Block)
	require.NoError(t, rlp.DecodeBytes(enc, b))
	var wire bytes.Buffer
	require.NoError(t, writeEncodedBlockChunk(&wire, types.Hash{}, b, enc))
	return b, wire.Bytes()
}

// serving answers with the wire of the hash asked for, in twenty pieces over the time;
// 0 is half of it and nothing more until the reader ends it.
func serving(wires map[types.Hash][]byte, over time.Duration) func(network.Stream) {
	return func(st network.Stream) {
		defer func() { _ = st.Close() }()
		var hash types.Hash
		_, _ = st.Read(hash[:])
		wire := wires[hash]
		if over == 0 {
			_, _ = st.Write(wire[:len(wire)/2])
			_, _ = st.Read(hash[:])
			return
		}
		for i := range 20 {
			if _, err := st.Write(wire[len(wire)*i/20 : len(wire)*(i+1)/20]); err != nil {
				return
			}
			time.Sleep(over / 20)
		}
	}
}

// Two listed members that don't go on fill the account with their transfers of two
// blocks, or the account is full without them. Both blocks come from a peer that isn't
// listed in the time it needs for them: it has a place beside the members.
func TestBlocksPastMembersThatStall(t *testing.T) {
	for _, certified := range []bool{true, false} {
		for _, total := range []uint64{0, 1000} {
			t.Run(fmt.Sprintf("certified=%v,total=%d", certified, total), func(t *testing.T) {
				t.Parallel()
				const full, over = 300_000, 2500 * time.Millisecond
				x := newBoundNet(t)
				x.s.bodies.size, x.s.bodies.total = full, total
				first, firstWire := filled(t, boundRoot, 0, full)
				second, secondWire := filled(t, first, 0, full)
				wires := map[types.Hash][]byte{first.Hash(): firstWire, second.Hash(): secondWire}
				members := []peer.ID{x.connect(serving(wires, 0)), x.connect(serving(wires, 0))}
				x.s.SetMemberPeers(members, nil)
				x.view(10, first, second)
				x.n.quietly(first, certified)
				x.n.quietly(second, certified)
				ask := func() {
					for _, b := range []*block.Block{first, second} {
						if certified {
							x.s.FetchBlockByHash(b.Hash())
						} else {
							x.s.fetchNamed(b.Hash())
						}
					}
				}
				ask()
				x.wait("the full account", func() bool {
					c := &bodyCharge{pid: "a peer", pot: potFetched}
					if x.s.bodies.take(c, full, x.s.bodyFacts()) {
						x.s.bodyDone(c)
						return false
					}
					return true
				})
				x.connect(serving(wires, over))
				for end := time.Now().Add(over + 3*time.Second); !x.has(first) || !x.has(second); time.Sleep(100 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatal("no block:", x.has(first), x.has(second))
					}
					ask()
				}
			})
		}
	}
}

// When those set aside are asked again and have no block any more, each hands its turn
// on to the next, and the last one has it.
func TestSetAsideOneAfterTheOther(t *testing.T) {
	const full = 300_000
	x := newBoundNet(t)
	x.s.bodies.size, x.s.bodies.total = full, 1000
	b, wire := filled(t, boundRoot, 0, full)
	wires := map[types.Hash][]byte{b.Hash(): wire}
	x.view(10, b)
	x.n.quietly(b, true)
	f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: anyView})
	aside := 0
	ask := func(serve func(network.Stream), waits bool) {
		if !waits {
			aside++
		}
		x.s.askPeer(f, x.connect(serve))
		x.wait("its turn", func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return len(f.spare) == aside && (len(f.open) == 1 || f.wait[fetchTurn{}] == len(f.open)-1)
		})
	}
	for range 1 + maxFetchWaiting {
		ask(serving(wires, 0), true)
	}
	for range 3 {
		var asked atomic.Int32
		ask(func(st network.Stream) {
			if asked.Add(1) == 1 {
				serving(wires, 0)(st)
			}
			_ = st.Close()
		}, false)
	}
	ask(serving(wires, 50*time.Millisecond), false)
	f.release() // nobody asks again
	require.Eventually(t, func() bool { return x.has(b) }, 20*time.Second, 10*time.Millisecond)
}

// A wrong body makes its peer late, also when it had to end for another transfer.
func TestWrongBodyThatCededIsLate(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: anyView})
	defer f.release()
	var release []func()
	for range maxBodyWork { // so that it ends between its last byte and the decode
		done, ok := x.s.bodyWork.enter(context.Background(), bodyTurn{current: true, member: true})
		require.True(t, ok)
		release = append(release, done)
	}
	from, to := newFakeStreamPair("a peer", "me")
	var asked atomic.Int32
	go otherBody(t, b, &asked)(from)
	got := make(chan *bodyCharge, 1)
	go func() {
		_, _ = to.Write(make([]byte, 32)) // the request
		_, charge, _ := x.s.readFetchedFrom(f, to, "a peer", func() {})
		got <- charge
	}()
	x.wait("the whole body", func() bool {
		x.s.bodyWork.mu.Lock()
		defer x.s.bodyWork.mu.Unlock()
		return len(x.s.bodyWork.waiting) == 1
	})
	x.s.bodies.mu.Lock()
	for c := range x.s.bodies.charges {
		c.ceded = true
	}
	x.s.bodies.mu.Unlock()
	for _, done := range release {
		done()
	}
	x.s.bodyDone(<-got)
	require.Equal(t, 1, f.late["a peer"])
}

// Those set aside are asked again when a transfer ended that had room, not for each
// peer that doesn't have the block.
func TestSetAsideAskedWhenRoomIsFree(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	x.n.quietly(b, true)
	began, ended := make(chan struct{}, 10), make(chan struct{}, 10)
	pid := x.connect(halfOf(t, b, 900<<10, began, ended))
	var hash types.Hash
	fails := x.connect(func(st network.Stream) {
		_, _ = st.Read(hash[:])
		var wire bytes.Buffer
		_ = writeEncodedBlockChunk(&wire, types.Hash{}, b, filledBlock(t, b, 900<<10))
		_, _ = st.Write(wire.Bytes()[:wire.Len()/2])
		_ = st.Close()
	})
	f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: anyView})
	defer f.release()
	f.setAside(&bodyCharge{pid: pid})
	for _, p := range x.s.cfg.p2p.Peers().Connected() {
		if p != pid && p != fails {
			x.s.askPeer(f, p) // it has no block
		}
	}
	x.wait("the answer", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(x.asked) == 1 && len(f.open) == 0
	})
	settle()
	require.Empty(t, began)
	x.s.askPeer(f, fails)
	x.wait("the one set aside", func() bool { return len(began) == 1 })
}

// A peer that was late in one fetch goes behind the others in the next ones, for some
// minutes or until it sends a right copy: they don't wait for its time again.
func TestLatePeerRememberedOverFetches(t *testing.T) {
	x := newBoundNet(t)
	x.s.bodies.size, x.s.bodies.total = 900<<10, 1000
	bs := family(3)
	x.view(10, bs...)
	serve := func(b *block.Block, pid peer.ID, half bool) (*bodyFetch, *bodyCharge) {
		var wire bytes.Buffer
		enc, err := rlp.EncodeToBytes(b)
		require.NoError(t, err)
		if half {
			enc = filledBlock(t, b, 900<<10)
		}
		require.NoError(t, writeEncodedBlockChunk(&wire, types.Hash{}, b, enc))
		from, to := newFakeStreamPair(pid, "me")
		n := wire.Len()
		if half {
			n /= 2
		}
		go func() { _, _ = from.Write(wire.Bytes()[:n]); _ = from.Close() }()
		f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: anyView})
		_, charge, _ := x.s.readFetchedFrom(f, to, pid, func() { _ = to.Reset() })
		return f, charge
	}
	f, c := serve(bs[0], "late", true)
	require.Equal(t, 1, f.late["late"])
	x.s.bodyDone(c)
	f.release()

	g := x.s.joinFetch(bs[1].Hash(), roadEngine, fetchWant{maxView: anyView})
	defer g.release()
	ended := make(chan struct{})
	_, err := x.s.chargeFetched(g, "late", 900<<10, func() { close(ended) })
	require.NoError(t, err)
	go func() { _, _ = x.s.chargeFetched(g, "another", 900<<10, func() {}) }()
	select {
	case <-ended:
	case <-time.After(fetchPlaceTime / 2):
		t.Fatal("the late one keeps the place for its time")
	}
	now := time.Now()
	require.True(t, x.s.fetches.late.has("late", now))
	require.False(t, x.s.fetches.late.has("late", now.Add(latePeerTime)))
	f, c = serve(bs[2], "late", false)
	x.s.bodyDone(c)
	f.release()
	require.False(t, x.s.fetches.late.has("late", now))
	for i := range maxLatePeers + 5 {
		x.s.fetches.late.add(peer.ID(types.Hash{byte(i), byte(i >> 8)}.Hex()), now)
	}
	require.Equal(t, maxLatePeers, x.s.fetches.late.table().Len())
}

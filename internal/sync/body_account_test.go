// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/holiman/uint256"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/rlp"
)

// Each pot has its bounds, and what is in one takes no room in another.
func TestBodyAccountBounds(t *testing.T) {
	const full = 1000
	a := bodyAccount{size: full, total: 100 * full}
	held, certified := map[types.Hash]bool{}, map[types.Hash]bool{}
	facts := bodyFacts{held: func(h types.Hash) bool { return held[h] },
		exempt: func(c *bodyCharge) bool { return c.fits && certified[c.hash] }}
	n := byte(0)
	take := func(pid peer.ID, pot bodyPot, size uint64) *bodyCharge {
		n++
		if c := (&bodyCharge{pid: pid, pot: pot, hash: types.Hash{n}}); a.take(c, size, facts) {
			return c
		}
		return nil
	}
	first := take("a", potOthers, full*7/6) // the wire form of a full block
	require.NotNil(t, first)
	require.NotNil(t, take("a", potOthers, full))
	require.Nil(t, take("a", potOthers, 1))
	for _, pid := range []peer.ID{"b", "c"} {
		require.NotNil(t, take(pid, potOthers, full))
		require.NotNil(t, take(pid, potOthers, full))
	}
	require.Nil(t, take("d", potOthers, 1))
	require.NotNil(t, take("a", potPushes, full))
	require.NotNil(t, take("b", potPushes, full))
	require.Nil(t, take("c", potPushes, 1))
	for _, pid := range []peer.ID{"a", "m1", "m2", "m3"} {
		require.NotNil(t, take(pid, potMembers, 2*full-1)) // counted as one
		require.NotNil(t, take(pid, potMembers, full))
	}
	require.Nil(t, take("m4", potMembers, 1))
	require.NotNil(t, take("m1", potLeader, full))
	require.NotNil(t, take("m1", potLeader, full))
	require.Nil(t, take("m1", potLeader, 1))
	require.NotNil(t, take("m2", potLeader, full))

	// A charge grows only into free room, and stays what it was otherwise.
	small := take("m2", potLeader, 10)
	require.NotNil(t, small)
	require.NotNil(t, take("m2", potLeader, full-10))
	require.False(t, a.take(small, 11, facts))
	require.Equal(t, uint64(10), small.size)
	require.Contains(t, a.charges, small)
	// Held by the gate it counts on; certified, it doesn't.
	held[first.hash] = true
	a.done(first, facts)
	require.Nil(t, take("d", potOthers, 1))
	certified[first.hash] = true
	second := take("d", potOthers, full)
	require.NotNil(t, second)
	// One body is exempt for a hash, and one is counted for the copies of it.
	certified[first.hash] = false
	a.done(second, facts)
	copyOf := &bodyCharge{pid: "d", pot: potOthers, hash: first.hash}
	held[first.hash] = false // gone from the gate
	require.True(t, a.take(copyOf, full, facts))
	require.NotContains(t, a.charges, first)
	held[first.hash] = true
	twin := &bodyCharge{pid: "m5", pot: potLeader, hash: first.hash}
	require.True(t, a.take(twin, full, facts))
	a.done(copyOf, facts)
	a.done(twin, facts)
	require.Contains(t, a.charges, copyOf)
	require.NotContains(t, a.charges, twin)
}

// An accepted body whose subscriber never gets it is let go and noted.
func TestBodyHandover(t *testing.T) {
	var a bodyAccount
	facts := bodyFacts{held: func(types.Hash) bool { return false }, exempt: func(*bodyCharge) bool { return false }}
	c := &bodyCharge{pid: "a", hash: types.Hash{1}}
	require.True(t, a.take(c, 10, facts))
	expired := make(chan struct{})
	a.hand(c, time.Millisecond, func() { close(expired) })
	<-expired
	require.Nil(t, a.claim(c.hash))
	require.Empty(t, a.charges)

	c = &bodyCharge{pid: "a", hash: types.Hash{2}}
	require.True(t, a.take(c, 10, facts))
	a.hand(c, time.Hour, func() { t.Error("expired") })
	require.Same(t, c, a.claim(c.hash))
	require.Len(t, a.charges, 1)
	a.done(c, facts)
	require.Empty(t, a.charges)
	require.Empty(t, a.handed)
}

// The leader's push of a full block is taken while the blocks that the leader and
// others passed on fill the account; one more of those gives way.
func TestLeaderFullBlockFits(t *testing.T) {
	const full = 300_000
	g := newGossipGate(t) // view 5, led by validator 1
	g.s.bodies.size, g.s.bodies.total = full, 100*full
	leader, member := peer.ID("the leader"), peer.ID("a member")
	g.s.SetMemberPeers([]peer.ID{leader, member}, map[peer.ID]int{leader: 1, member: 2})
	for i, pid := range []peer.ID{leader, leader, member, member, "a", "a", "b", "b", "c", "c"} {
		require.NotNil(t, g.s.chargeBody(pid, laneTopic, types.Hash{byte(i), 1}, full))
	}
	for i, pid := range []peer.ID{leader, member, "a", "d"} {
		h := g.ofView(4, i+1)
		require.Equal(t, pubsub.ValidationIgnore, g.send(pid, h))
		require.Contains(t, g.s.gaveWay.list(), h.Hash())
	}
	h := g.header(5, gossipGateGas)
	place, charge, err := g.s.pushedHeaderCheck(context.Background(), leader, h, full)
	require.NoError(t, err)
	require.Equal(t, potLeader, charge.pot)
	place.leave()
	_, _, err = g.s.pushedHeaderCheck(context.Background(), member, g.header(6, gossipGateGas), full)
	require.NoError(t, err, "validator 2 leads the next view")
	_, _, err = g.s.pushedHeaderCheck(context.Background(), member, g.header(7, gossipGateGas), full)
	require.ErrorIs(t, err, errNoRoom, "validator 3 leads that view")
}

// filledBlock encodes b with one transaction that makes it about size bytes long.
func filledBlock(t *testing.T, b *block.Block, size int) []byte {
	t.Helper()
	data := make([]byte, size-2000)
	_, _ = rand.Read(data)
	tx := transaction.NewTx(&transaction.LegacyTx{GasPrice: uint256.NewInt(1), Value: uint256.NewInt(0), Data: data,
		V: uint256.NewInt(27), R: uint256.NewInt(1), S: uint256.NewInt(1)})
	enc, err := rlp.EncodeToBytes(block.NewBlock(b.Header(), []*transaction.Transaction{tx}))
	require.NoError(t, err)
	require.Greater(t, len(enc), size-2000)
	require.LessOrEqual(t, len(enc), size)
	return enc
}

// Pushes that are announced and not sent hold no room of the topic: a full block of
// another peer is passed on beside them.
func TestStalledPushesLeaveTheTopicItsRoom(t *testing.T) {
	const full = 300_000
	x := newBoundNet(t)
	x.s.bodies.size = full
	x.s.cfg.initialSync = syncUFakeChecker{}
	bs := family(7)
	x.view(10, bs...)
	var done []chan struct{}
	var from []*fakeStream
	for i, b := range bs[:6] {
		f, to := newFakeStreamPair(peer.ID(fmt.Sprint("stranger ", i/2)), "me")
		var wire bytes.Buffer
		require.NoError(t, writeEncodedBlockChunk(&wire, types.Hash{}, b, filledBlock(t, b, full)))
		end := make(chan struct{})
		go func() { defer close(end); x.s.blockPushStreamHandler(to) }()
		go func() { _, _ = f.Write(wire.Bytes()[:wire.Len()/2]) }()
		from, done = append(from, f), append(done, end)
	}
	pushes := func() (n int) {
		x.s.bodies.mu.Lock()
		defer x.s.bodies.mu.Unlock()
		for c := range x.s.bodies.charges {
			if c.size > full*9/10 {
				n++
			}
		}
		return n
	}
	x.wait("the pushes", func() bool { return pushes() == 2 && len(x.s.gaveWay.list()) == 4 })

	g := &gossipGate{t: t, s: x.s, names: x.n}
	require.Equal(t, pubsub.ValidationAccept, g.sendRaw("a fourth stranger", filledBlock(t, bs[6], full)))
	for i := range from {
		_ = from[i].Reset()
		<-done[i]
	}
}

// Whatever becomes of a block, nothing stays charged for it.
func TestBodyChargeEnds(t *testing.T) {
	g := newGossipGate(t)
	g.s.ctx = context.Background()
	pid := peer.ID("a peer")
	badSeal, wrongBody, junk := g.header(5, gossipGateGas), g.header(6, gossipGateGas), g.header(7, gossipGateGas)
	g.names.badSeal[badSeal.Hash()] = true
	early := g.header(math.MaxUint32, gossipGateGas) // its time is far ahead
	g.names.views[early.Hash()] = 8
	require.Equal(t, pubsub.ValidationReject, g.send(pid, badSeal))
	require.Equal(t, pubsub.ValidationReject, g.send(pid, junk, []byte{0xff}))
	require.Equal(t, pubsub.ValidationIgnore, g.send(pid, early))
	enc, err := rlp.EncodeToBytes([]interface{}{wrongBody, [][]byte{}, []*block.Verify{}, []*block.Reward{{Amount: uint256.NewInt(1)}}})
	require.NoError(t, err)
	require.Equal(t, pubsub.ValidationReject, g.sendRaw(pid, enc))
	require.Empty(t, g.s.bodies.charges)

	good := g.header(8, gossipGateGas)
	require.Equal(t, pubsub.ValidationAccept, g.send(pid, good))
	require.Len(t, g.s.bodies.charges, 1)
	g.s.claimBody(good.Hash())()
	require.Empty(t, g.s.bodies.charges)
}

// A body that waits for its name stays charged, by push and from the topic, until
// the gate lets it go.
func TestWaitingBodyStaysCharged(t *testing.T) {
	x := newBoundNet(t)
	bs := family(3)
	x.view(10, bs...)
	x.pushStream(bs[0]) // the first of its view runs
	x.wait("the first block", func() bool { return x.has(bs[0]) })
	x.pushStream(bs[1])
	charges := func() int {
		x.s.bodies.mu.Lock()
		defer x.s.bodies.mu.Unlock()
		n := 0
		for c := range x.s.bodies.charges {
			if c.active || x.s.bodyFacts().held(c.hash) {
				n++
			}
		}
		return n
	}
	x.wait("one waiting body", func() bool { return charges() == 1 })
	x.n.certify(bs[1])
	x.wait("the second block", func() bool { return x.has(bs[1]) && charges() == 0 })
}

// fullNet is a node in view 23 that executes nothing without a certificate. Three
// peers have passed on two full blocks each, of the views from first on, that wait
// for a name.
func fullNet(t *testing.T, first uint64) (x *boundNet, send func(peer.ID, *block.Block) pubsub.ValidationResult, waiting []*block.Block) {
	const full = 300_000
	x = newBoundNet(t)
	x.s.bodies.size, x.s.bodies.total = full, 100*full // the bounds of the pots
	x.s.cfg.initialSync = syncUFakeChecker{}
	x.n.enter(23, 22)
	g := &gossipGate{t: t, s: x.s, names: x.n}
	send = func(pid peer.ID, b *block.Block) pubsub.ValidationResult {
		msg := g.message(g.wire(filledBlock(t, b, full)))
		res, _ := x.s.validateBlockPubSub(context.Background(), pid, msg)
		if res == pubsub.ValidationAccept {
			x.gossip(msg.ValidatorData.(*block.Block))
		}
		return res
	}
	waiting = family(6)
	for i, b := range waiting {
		x.view(first+uint64(i/2), b)
		require.Equal(t, pubsub.ValidationAccept, send(peer.ID(fmt.Sprint("giver ", i/2)), b))
	}
	require.Equal(t, waiting, x.waits(waiting))
	return x, send, waiting
}

// waits returns those of bs that wait in the gate.
func (x *boundNet) waits(bs []*block.Block) (out []*block.Block) {
	for _, b := range bs {
		if x.s.unnamed.Load().here(b.Hash()) {
			out = append(out, b)
		}
	}
	return out
}

// When there is no room, waiting bodies without a name give way to a sealed block
// nearer to this node's view, the one farthest behind first, and are fetched when
// they are named.
func TestWaitingBodyGivesWay(t *testing.T) {
	x, send, old := fullNet(t, 20)
	bs := family(10)[6:]
	unsealed, next, low, own := bs[0], bs[1], bs[2], bs[3]
	x.n.badSeal[unsealed.Hash()] = true
	x.view(23, unsealed, next, own)
	x.view(19, low)
	require.Equal(t, pubsub.ValidationReject, send("a stranger", unsealed))
	require.Equal(t, pubsub.ValidationIgnore, send("a stranger", low))
	require.Equal(t, old, x.waits(old), "neither makes room")

	require.Equal(t, pubsub.ValidationAccept, send("a stranger", next))
	require.Len(t, x.waits(old[:2]), 1, "one of view 20 gave way")
	require.Equal(t, old[2:], x.waits(old[2:]))
	// For a peer that has its share a body of its own gives way.
	left := x.waits(old[:2])
	require.Equal(t, pubsub.ValidationAccept, send("giver 1", own))
	require.Equal(t, left, x.waits(old[:2]))
	require.Len(t, x.waits(old[2:4]), 1)
	require.Equal(t, old[4:], x.waits(old[4:]))
	require.Empty(t, x.s.bodies.over)

	gone := old[0]
	if left[0] == gone {
		gone = old[1]
	}
	x.serve(gone)
	x.n.certify(gone)
	x.wait("the block that gave way", func() bool { return x.has(gone) })
}

// Bodies of views farther ahead give way to one of the current view, the farthest
// first, and none of the current or next view, or behind, gives way to them.
func TestFarViewsGiveWay(t *testing.T) {
	x, send, old := fullNet(t, 31)
	bs := family(10)[6:]
	x.view(23, bs[0])
	x.view(22, bs[1])
	x.view(24, bs[2])
	require.Equal(t, pubsub.ValidationAccept, send("a stranger", bs[0]))
	require.Equal(t, old[:4], x.waits(old[:4]))
	require.Len(t, x.waits(old[4:]), 1, "one of view 33 gave way")
	require.Equal(t, pubsub.ValidationAccept, send("a stranger", bs[1]))
	require.Equal(t, old[:4], x.waits(old))
	require.Equal(t, pubsub.ValidationAccept, send("another", bs[2]))
	require.Len(t, x.waits(old), 3)

	x, send, old = fullNet(t, 22) // views 22, 23 and 24
	x.view(25, bs[0])
	x.view(40, bs[1])
	require.Equal(t, pubsub.ValidationIgnore, send("a stranger", bs[0]))
	require.Equal(t, pubsub.ValidationIgnore, send("a stranger", bs[1]))
	require.Equal(t, old, x.waits(old))
}

// A waiting body doesn't count from its certificate on: a full block has room beside
// it while it is imported, and no other gives way.
func TestCertifiedBodyDoesNotCount(t *testing.T) {
	x, send, old := fullNet(t, 20)
	x.c.hold = make(chan struct{})
	defer close(x.c.hold)
	x.n.certify(old[5])
	next := family(7)[6]
	x.view(23, next)
	require.Equal(t, pubsub.ValidationAccept, send("a stranger", next))
	require.Equal(t, old, x.waits(old))
}

// One block in a pot is judged beyond the bound, and only if the waiting bodies are
// enough to make its room.
func TestBlockBeyondTheBound(t *testing.T) {
	const full = 1000
	a := bodyAccount{size: full, total: 100 * full}
	facts := bodyFacts{held: func(types.Hash) bool { return true }, exempt: func(*bodyCharge) bool { return false }}
	yields := map[types.Hash]uint64{}
	for i := range byte(6) {
		c := &bodyCharge{pid: peer.ID(fmt.Sprint(i / 2)), hash: types.Hash{i + 1}}
		require.True(t, a.take(c, full, facts))
		if i > 0 { // the first one is still being judged
			a.done(c, facts)
		}
	}
	first := &bodyCharge{pid: "a", hash: types.Hash{10}}
	require.False(t, a.takeOver(first, full, facts, yields, false))
	yields[types.Hash{1}] = 7
	require.False(t, a.takeOver(first, full, facts, yields, false), "it isn't waiting")
	yields[types.Hash{5}], yields[types.Hash{3}] = 3, 5
	require.True(t, a.takeOver(first, full, facts, yields, false))
	second := &bodyCharge{pid: "b", hash: types.Hash{11}}
	require.False(t, a.takeOver(second, full, facts, yields, false))
	hash, ok := a.farthest(first, full, facts, yields)
	require.True(t, ok)
	require.Equal(t, types.Hash{3}, hash)
	a.done(first, facts)
	require.True(t, a.takeOver(second, full, facts, yields, false))
	a.done(second, facts)
	require.Empty(t, a.over)
}

// Whatever the bound of all pots is, two blocks of the current view from the topic have
// a place, and the leader's push has one, and no other view does.
func TestCurrentViewHasItsPlace(t *testing.T) {
	const full = 300_000
	x := newBoundNet(t)
	x.s.bodies.size, x.s.bodies.total = full, 1000
	x.s.cfg.initialSync = syncUFakeChecker{}
	x.n.enter(9, 8) // led by validator 1; nothing runs without a certificate
	x.s.SetMemberPeers([]peer.ID{"the leader"}, map[peer.ID]int{"the leader": 1})
	g := &gossipGate{t: t, s: x.s, names: x.n}
	send := func(pid peer.ID, b *block.Block) pubsub.ValidationResult {
		msg := g.message(g.wire(filledBlock(t, b, full)))
		res, _ := x.s.validateBlockPubSub(context.Background(), pid, msg)
		if res == pubsub.ValidationAccept {
			x.gossip(msg.ValidatorData.(*block.Block))
		}
		return res
	}
	push := func(pid peer.ID, b *block.Block) *bodyCharge {
		place, charge, err := x.s.pushedHeaderCheck(context.Background(), pid, b.Header().(*block.Header), full)
		if err != nil {
			require.ErrorIs(t, err, errNoRoom)
			return nil
		}
		place.leave()
		return charge
	}
	bs := family(8)
	x.view(9, bs[:4]...)
	x.view(10, bs[4:6]...)
	x.view(8, bs[6])
	require.Equal(t, pubsub.ValidationIgnore, send("a", bs[4]), "the next view")
	require.Equal(t, pubsub.ValidationIgnore, send("a", bs[6]))
	require.Nil(t, push("a stranger", bs[0]), "a push of another peer")
	require.Equal(t, pubsub.ValidationAccept, send("a", bs[0]))
	require.Equal(t, pubsub.ValidationIgnore, send("b", bs[0]), "the right body is here")
	charge := push("the leader", bs[1])
	require.NotNil(t, charge)
	require.Nil(t, push("the leader", bs[2]), "one push")
	require.Equal(t, pubsub.ValidationAccept, send("b", bs[2]))
	require.Equal(t, pubsub.ValidationIgnore, send("b", bs[3]), "a third block of the view")
	x.s.bodyDone(charge)
	require.Len(t, x.waits(bs), 2)

	// The next view has its places at once: what waits since this one gives way.
	x.n.enter(10, 9)
	require.Equal(t, pubsub.ValidationAccept, send("c", bs[4]))
	require.Equal(t, bs[4:5], x.waits(bs))
	require.Equal(t, pubsub.ValidationAccept, send("d", bs[5]))
	require.Equal(t, bs[4:6], x.waits(bs))
}

// All pots together have one bound.
func TestBodyBoundOfAllPots(t *testing.T) {
	const full = 1000
	a := bodyAccount{size: full, total: 4 * full}
	facts := bodyFacts{held: func(types.Hash) bool { return true }, exempt: func(c *bodyCharge) bool { return c.fits }}
	var cs []*bodyCharge
	for i, pot := range []bodyPot{potOthers, potPushes, potMembers, potMembers, potLeader} {
		c := &bodyCharge{pid: "a", hash: types.Hash{byte(i)}, pot: pot}
		require.Equal(t, i < 4, a.take(c, full, facts), "pot %d", pot)
		cs = append(cs, c)
	}
	a.done(cs[0], facts)
	require.True(t, a.take(cs[4], full, facts), "the right body of a certified block doesn't count")
	copyOf := &bodyCharge{pid: "b", hash: cs[0].hash, pot: potMembers, fits: true}
	require.False(t, a.take(copyOf, full+1, facts))
	require.Equal(t, uint64(8*full), (&bodyAccount{size: full}).most())
	require.Equal(t, uint64(512<<20), new(bodyAccount).most())
}

// When the bound of all pots keeps a body out, the waiting ones give way whatever pot
// they are in, in the order of wayRank.
func TestWaitingBodiesOfAllPotsGiveWay(t *testing.T) {
	const full = 1000
	a := bodyAccount{size: full, total: 4 * full}
	facts := bodyFacts{held: func(types.Hash) bool { return true }, exempt: func(*bodyCharge) bool { return false }}
	yields := map[types.Hash]uint64{}
	for i, pot := range []bodyPot{potMembers, potMembers, potOthers, potOthers} {
		c := &bodyCharge{pid: "a", pot: pot, hash: types.Hash{byte(i + 1)}}
		require.True(t, a.take(c, full, facts))
		a.done(c, facts)
	}
	gives := func(pid peer.ID, pot bodyPot, want byte) {
		t.Helper()
		hash, ok := a.farthest(&bodyCharge{pid: pid, pot: pot, hash: types.Hash{9}}, full, facts, yields)
		require.Equal(t, want != 0, ok)
		require.Equal(t, types.Hash{want}, hash)
	}
	gives("b", potLeader, 0)
	yields[types.Hash{3}] = 5
	gives("b", potLeader, 3)
	gives("b", potMembers, 3)
	yields[types.Hash{4}], yields[types.Hash{1}] = 6, 7
	gives("b", potLeader, 1)
	gives("a", potOthers, 4) // its own share is full
}

// Half of the bound of all pots is for the listed members. What isn't theirs leaves
// them the part that is free, also the second transfer of a fetch.
func TestMembersShare(t *testing.T) {
	const full = 1000
	a := bodyAccount{size: full, total: 8 * full}
	facts := bodyFacts{held: func(types.Hash) bool { return true }, exempt: func(*bodyCharge) bool { return false }}
	n := byte(0)
	charge := func(pid peer.ID, pot bodyPot) *bodyCharge {
		n++
		return &bodyCharge{pid: pid, pot: pot, hash: types.Hash{n}}
	}
	take := func(pid peer.ID, pot bodyPot) bool { return a.take(charge(pid, pot), full, facts) }
	require.True(t, take("a", potPushes))
	require.True(t, take("a", potPushes))
	require.True(t, take("a", potOthers))
	require.True(t, take("a", potOthers))
	require.False(t, take("b", potOthers))
	f := newBodyFetch(context.Background(), types.Hash{1})
	fetch := func(pid peer.ID) bool {
		c := charge(pid, potFetched)
		c.fetch, c.until = f, time.Now().Add(time.Hour)
		return a.takeFetched(c, full, time.Now(), facts)
	}
	require.True(t, fetch("a"), "the first transfer")
	require.False(t, fetch("b"))
	waits := charge("m1", potMembers)
	require.True(t, a.take(waits, full, facts))
	a.done(waits, facts)
	require.True(t, take("m1", potMembers))
	require.False(t, fetch("b"), "the members have a place left")
	require.True(t, take("m2", potLeader))
	require.False(t, take("m2", potLeader))

	// The members' body makes no room for others inside their share.
	_, ok := a.farthest(charge("b", potOthers), full, facts, map[types.Hash]uint64{waits.hash: 7})
	require.False(t, ok)
	hash, ok := a.farthest(charge("m2", potLeader), full, facts, map[types.Hash]uint64{waits.hash: 7})
	require.True(t, ok)
	require.Equal(t, waits.hash, hash)
}

// A copy whose body isn't known to be right keeps neither a second copy out nor the
// leader's push.
func TestKeptCopies(t *testing.T) {
	const full = 1000
	a := bodyAccount{size: full, total: 1}
	facts := bodyFacts{held: func(types.Hash) bool { return false }, exempt: func(*bodyCharge) bool { return false }}
	keep := func(pot bodyPot, hash byte) *bodyCharge {
		if c := (&bodyCharge{pid: "a", pot: pot, hash: types.Hash{hash}}); a.keep(c, full, 9, facts) {
			return c
		}
		return nil
	}
	first := keep(potMembers, 1)
	require.NotNil(t, first)
	second := keep(potOthers, 1)
	require.NotNil(t, second)
	require.Nil(t, keep(potOthers, 1))
	push := keep(potLeader, 1)
	require.NotNil(t, push)
	require.Nil(t, keep(potLeader, 1))
	require.NotNil(t, keep(potOthers, 2))
	require.Nil(t, keep(potOthers, 3))
	a.done(first, facts)
	second.fits = true
	require.Nil(t, keep(potOthers, 1))
}

// Blocks of the current view are judged beyond the bound one of each peer, beside the
// one of the pot.
func TestCurrentBlocksBeyondTheBound(t *testing.T) {
	a := bodyAccount{size: 1000, total: 1}
	facts := bodyFacts{held: func(types.Hash) bool { return false }, exempt: func(*bodyCharge) bool { return false }}
	over := func(pid peer.ID, current bool) (*bodyCharge, bool) {
		c := &bodyCharge{pid: pid, pot: potMembers}
		return c, a.takeOver(c, 1000, facts, nil, current)
	}
	first, ok := over("a", true)
	require.True(t, ok)
	_, ok = over("a", true)
	require.False(t, ok)
	second, ok := over("b", true)
	require.True(t, ok)
	_, ok = over("c", false)
	require.False(t, ok)
	a.done(first, facts)
	third, ok := over("a", true)
	require.True(t, ok)
	a.done(second, facts)
	a.done(third, facts)
	require.Empty(t, a.over)
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	gosync "sync"
	"testing"
	"time"

	"github.com/golang/snappy"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/params"
)

const gossipGateGas = 480_000_000

// gossipGateChain is a boundChain whose profile-1 config has a gas limit.
type gossipGateChain struct{ *boundChain }

func (c gossipGateChain) Config() *params.ChainConfig {
	return &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{GasLimit: gossipGateGas}}
}

// otherProfileChain is a chain without profile 1.
type otherProfileChain struct{ *boundChain }

func (otherProfileChain) Config() *params.ChainConfig { return &params.ChainConfig{} }

type gossipGate struct {
	t     *testing.T
	s     *Service
	names *boundNamer
}

func newGossipGate(t *testing.T) *gossipGate {
	bad, err := lru.New[types.Hash, bool](8)
	require.NoError(t, err)
	n := &boundNamer{views: map[types.Hash]uint64{}, names: map[types.Hash]bool{}, badSeal: map[types.Hash]bool{},
		checked: map[types.Hash]bool{}, first: 5, last: 8}
	s := &Service{badBlockCache: bad, cfg: &config{p2p: newFakeP2P(t), initialSync: syncUFakeChecker{},
		chain: gossipGateChain{newBoundChain(boundRoot)}, blockImportNotifier: n}}
	return &gossipGate{t: t, s: s, names: n}
}

// header makes a header of view, sealed right.
func (g *gossipGate) header(view uint64, gas uint64) *block.Header {
	h := &block.Header{ParentHash: boundRoot.Hash(), Number: uint256.NewInt(100), Difficulty: uint256.NewInt(0),
		BaseFee: uint256.NewInt(1), GasLimit: gas, Time: view}
	g.names.mu.Lock()
	defer g.names.mu.Unlock()
	g.names.views[h.Hash()] = view
	return h
}

// send hands the validator a block of h with rawTxs, as pid passed it on.
func (g *gossipGate) send(pid peer.ID, h *block.Header, rawTxs ...[]byte) pubsub.ValidationResult {
	g.t.Helper()
	enc, err := rlp.EncodeToBytes([]interface{}{h, rawTxs, []*block.Verify{}, []*block.Reward{}})
	require.NoError(g.t, err)
	return g.sendRaw(pid, enc)
}

func (g *gossipGate) sendRaw(pid peer.ID, data []byte) pubsub.ValidationResult {
	g.t.Helper()
	return g.sendWire(pid, g.wire(data))
}

func (g *gossipGate) wire(data []byte) []byte {
	g.t.Helper()
	var wire bytes.Buffer
	_, err := encoder.SszNetworkEncoder{}.EncodeGossip(&wire, &rawSSZBytes{data: data})
	require.NoError(g.t, err)
	return wire.Bytes()
}

func (g *gossipGate) sendWire(pid peer.ID, data []byte) pubsub.ValidationResult {
	res, _ := g.s.validateBlockPubSub(context.Background(), pid, g.message(data))
	return res
}

func (g *gossipGate) message(data []byte) *pubsub.Message {
	topic := "/n42/00000000/block/ssz_snappy"
	return &pubsub.Message{Message: &pb.Message{Topic: &topic, Data: data}}
}

// TestGossipBlockHeaderFirst: the header decides before the body is decoded,
// and only a block with the right seal and a body that decodes is passed on.
func TestGossipBlockHeaderFirst(t *testing.T) {
	g := newGossipGate(t)
	pid := peer.ID("a peer")
	junk := []byte{0xff} // no transaction

	require.Equal(t, pubsub.ValidationAccept, g.send(pid, g.header(5, gossipGateGas)))
	// Built in an earlier view and proposed again: the header's own view counts.
	require.Equal(t, pubsub.ValidationAccept, g.send(pid, g.header(2, gossipGateGas)))

	bad := g.header(6, gossipGateGas)
	g.names.badSeal[bad.Hash()] = true
	require.Equal(t, pubsub.ValidationReject, g.send(pid, bad))
	require.Equal(t, pubsub.ValidationReject, g.send(pid, g.header(7, gossipGateGas+1)))
	require.Equal(t, pubsub.ValidationReject, g.send(pid, g.header(math.MaxUint64, gossipGateGas)))
	require.Equal(t, pubsub.ValidationReject, g.sendRaw(pid, []byte("no block")))
	require.Equal(t, pubsub.ValidationReject, g.send(pid, g.header(8, gossipGateGas), junk))

	// Not to be judged here: no charge, and the body isn't looked at.
	require.Equal(t, pubsub.ValidationIgnore, g.send(pid, g.header(1000, gossipGateGas), junk))
	g.s.cfg.blockImportNotifier = nil
	require.Equal(t, pubsub.ValidationIgnore, g.send(pid, g.header(9, gossipGateGas), junk))
}

// TestGossipBlockWrongBodyFirst: a right header with another body is refused
// and leaves no mark; the block with the right body is then taken.
func TestGossipBlockWrongBodyFirst(t *testing.T) {
	g := newGossipGate(t)
	pid := peer.ID("a peer")
	h := g.header(5, gossipGateGas)
	enc, err := rlp.EncodeToBytes([]interface{}{h, [][]byte{}, []*block.Verify{},
		[]*block.Reward{{Amount: uint256.NewInt(1)}}}) // boundChain: a body with rewards is wrong
	require.NoError(t, err)
	require.Equal(t, pubsub.ValidationReject, g.sendRaw(pid, enc))
	require.False(t, g.s.hasBadBlock(h.Hash()))
	require.Equal(t, pubsub.ValidationAccept, g.send(pid, h))
}

// TestGossipBlockMemberNotCharged: what is refused from a listed member is not
// passed on, and doesn't charge the member.
func TestGossipBlockMemberNotCharged(t *testing.T) {
	g := newGossipGate(t)
	member, other := peer.ID("a member"), peer.ID("another peer")
	g.s.SetMemberPeers([]peer.ID{member}, nil)
	bad := g.header(6, gossipGateGas)
	g.names.badSeal[bad.Hash()] = true
	for _, h := range []*block.Header{bad, g.header(7, gossipGateGas+1)} {
		require.Equal(t, pubsub.ValidationIgnore, g.send(member, h))
		require.Equal(t, pubsub.ValidationReject, g.send(other, h))
	}
	require.Equal(t, pubsub.ValidationIgnore, g.send(member, g.header(8, gossipGateGas), []byte{0xff}))
	require.Equal(t, pubsub.ValidationAccept, g.send(member, g.header(5, gossipGateGas)))
}

// sealNamer counts the seal checks and how many run at one time.
type sealNamer struct {
	*boundNamer
	hold chan struct{} // a header that isn't good waits for one receive
	good map[types.Hash]bool

	mu                gosync.Mutex
	running, max, all int
}

func (n *sealNamer) UnaskedViewLimit(block.IHeader) uint64 { return math.MaxUint64 - 1 }
func (n *sealNamer) CheckBlockProposer(h block.IHeader) error {
	if h.(*block.Header).Coinbase != (types.Address{}) {
		return errors.New("not the leader")
	}
	return nil
}
func (n *sealNamer) CheckBlockSeal(h block.IHeader) error {
	n.mu.Lock()
	n.running, n.all = n.running+1, n.all+1
	n.max = max(n.max, n.running)
	n.mu.Unlock()
	defer func() { n.mu.Lock(); n.running--; n.mu.Unlock() }()
	if n.good[h.Hash()] {
		return nil
	}
	<-n.hold
	return errors.New("wrong seal")
}
func (n *sealNamer) checks() (running, all int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.running, n.all
}

// TestGossipSealPlaces: a peer that sends many headers with wrong seals has a few
// of them waiting; the others give way at no charge, a good block too. The good
// block of another peer has its turn, and no header is checked twice.
func TestGossipSealPlaces(t *testing.T) {
	g := newGossipGate(t)
	n := &sealNamer{boundNamer: g.names, hold: make(chan struct{}), good: map[types.Hash]bool{}}
	g.s.cfg.blockImportNotifier = n
	busy, other := peer.ID("a peer"), peer.ID("another peer")

	var headers []*block.Header
	for v := uint64(10); v < 10+maxGossipSealWaiting; v++ {
		headers = append(headers, g.header(v, gossipGateGas))
	}
	late, good := g.header(5, gossipGateGas), g.header(6, gossipGateGas)
	n.good[late.Hash()], n.good[good.Hash()] = true, true

	results := make(chan pubsub.ValidationResult, len(headers))
	for _, h := range headers {
		go func() { results <- g.send(busy, h) }()
	}
	waiting := func() int {
		g.s.gossipSeals.mu.Lock()
		defer g.s.gossipSeals.mu.Unlock()
		if p := g.s.gossipSeals.peers[laneKey{busy, laneTopic}]; p != nil {
			return p.waiting
		}
		return 0
	}
	require.Eventually(t, func() bool {
		running, _ := n.checks()
		return running == 1 && waiting() == maxGossipSealWaiting
	}, 10*time.Second, time.Millisecond)

	// Over its share: ignored without a check. A header that names another
	// leader is refused before that.
	require.Equal(t, pubsub.ValidationIgnore, g.send(busy, late))
	wrong := g.header(7, gossipGateGas)
	wrong.Coinbase = types.Address{1}
	wrong = block.CopyHeader(wrong)
	g.names.views[wrong.Hash()] = 7
	require.Equal(t, pubsub.ValidationReject, g.send(busy, wrong))
	_, all := n.checks()
	require.Equal(t, 1, all)

	// The busy peer's check still runs: the good block of another peer passes it.
	require.Equal(t, pubsub.ValidationAccept, g.send(other, good))
	for range headers {
		n.hold <- struct{}{}
	}
	for range headers {
		require.Equal(t, pubsub.ValidationReject, <-results)
	}
	require.LessOrEqual(t, n.max, maxGossipSealChecks)
	require.Zero(t, waiting())

	// The refused headers again, with another body: no second check.
	_, all = n.checks()
	for _, h := range headers {
		require.Equal(t, pubsub.ValidationReject, g.send(other, h, []byte{1}))
	}
	_, again := n.checks()
	require.Equal(t, all, again)
	// The ignored block has left nothing behind that keeps it out.
	require.Equal(t, pubsub.ValidationAccept, g.send(other, late))
}

// TestGossipBlockPassedOnce: a block is passed on once, whatever its encoding, and
// not at all when its header view is outside the window. Push takes it as before.
func TestGossipBlockPassedOnce(t *testing.T) {
	g := newGossipGate(t)
	g.names.first, g.names.low = 100, 84
	pid, other := peer.ID("a peer"), peer.ID("another peer")

	// An old genuine block, and a sealed one of a far view.
	old, far := g.header(83, gossipGateGas), g.header(151, gossipGateGas)
	require.Equal(t, pubsub.ValidationIgnore, g.send(pid, old))
	require.Equal(t, pubsub.ValidationIgnore, g.send(pid, far))
	require.NoError(t, pushCheck(g.s, pid, old))

	// The first and the last view of the window. The first one is a block
	// proposed again at the end of its tenure and seen for the first time.
	require.Equal(t, pubsub.ValidationAccept, g.send(pid, g.header(84, gossipGateGas)))
	require.Equal(t, pubsub.ValidationAccept, g.send(pid, g.header(150, gossipGateGas)))

	// The same block in a second encoding, from another peer. A copy with a wrong
	// body before it doesn't count.
	h := g.header(101, gossipGateGas)
	require.Equal(t, pubsub.ValidationReject, g.send(pid, h, []byte{0xff}))
	enc, err := rlp.EncodeToBytes([]interface{}{h, [][]byte{}, []*block.Verify{}, []*block.Reward{}})
	require.NoError(t, err)
	first, second := g.wire(enc), literalSnappy(enc)
	require.NotEqual(t, first, second)
	plain, err := snappy.Decode(nil, second)
	require.NoError(t, err)
	require.Equal(t, enc, plain)
	require.Equal(t, pubsub.ValidationAccept, g.sendWire(pid, first))
	require.Equal(t, pubsub.ValidationIgnore, g.sendWire(other, second))
	require.Equal(t, pubsub.ValidationIgnore, g.sendWire(pid, first))

	// Of copies that arrive together one is passed on.
	enc, err = rlp.EncodeToBytes([]interface{}{g.header(102, gossipGateGas), [][]byte{}, []*block.Verify{}, []*block.Reward{}})
	require.NoError(t, err)
	copyOf := g.wire(enc)
	results := make(chan pubsub.ValidationResult, 6)
	for i := range cap(results) {
		go func() { results <- g.sendWire(peer.ID(fmt.Sprint("peer ", i)), copyOf) }()
	}
	accepted := 0
	for range cap(results) {
		if r := <-results; r == pubsub.ValidationAccept {
			accepted++
		} else {
			require.Equal(t, pubsub.ValidationIgnore, r)
		}
	}
	require.Equal(t, 1, accepted)
}

// literalSnappy encodes data (block form) in literals of one byte.
func literalSnappy(data []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(len(data)))
	for _, b := range data {
		out = append(out, 0, b)
	}
	return out
}

func pushCheck(s *Service, pid peer.ID, h *block.Header) error {
	place, charge, err := s.pushedHeaderCheck(context.Background(), pid, h, 1000)
	if err == nil {
		place.leave()
		s.bodyDone(charge)
	}
	return err
}

// TestPushedHeaderCheck: a pushed block is judged by its header like one from the
// topic, and a refusal leaves no mark on the hash.
func TestPushedHeaderCheck(t *testing.T) {
	g := newGossipGate(t)
	pid := peer.ID("a peer")
	good, bad, far := g.header(5, gossipGateGas), g.header(6, gossipGateGas), g.header(1000, gossipGateGas)
	g.names.badSeal[bad.Hash()] = true
	require.NoError(t, pushCheck(g.s, pid, good))
	for _, h := range []*block.Header{bad, far, g.header(7, gossipGateGas+1), {}} {
		require.Error(t, pushCheck(g.s, pid, h))
		require.False(t, g.s.hasBadBlock(h.Hash()))
	}
}

// TestPushReadsPerPeer: the reads of one peer are bounded, those of another aren't
// touched by it.
func TestPushReadsPerPeer(t *testing.T) {
	var p pushReads
	var leave []func()
	for range maxPushReads {
		done, ok := p.enter("a peer", maxPushReads)
		require.True(t, ok)
		leave = append(leave, done)
	}
	_, ok := p.enter("a peer", maxPushReads)
	require.False(t, ok)
	other, ok := p.enter("another peer", maxPushReads)
	require.True(t, ok)
	other()
	leave[0]()
	_, ok = p.enter("a peer", maxPushReads)
	require.True(t, ok)
}

// TestSealCheckerMissingLine: a consensus layer that can't judge a header leaves
// the node without unasked blocks, and the start says so.
func TestSealCheckerMissingLine(t *testing.T) {
	const line = "ALARM sync: no block is taken from the topic"
	x := newBoundNet(t)
	require.Empty(t, testlog.Lines(t, line, func() { x.s.SetBlockImportNotifier(x.n) }))
	require.Len(t, testlog.Lines(t, line, func() { x.s.SetBlockImportNotifier(&syncUFakeNotifier{}) }), 1)
	x.s.cfg.chain = otherProfileChain{x.c}
	require.Empty(t, testlog.Lines(t, line, func() { x.s.SetBlockImportNotifier(&syncUFakeNotifier{}) }))
}

// TestGossipBlockKnownBad: a block that this node knows as bad, or whose parent
// it knows as bad, is counted and ignored, whoever passed it on: the sender may
// not know. A message that doesn't decode is the sender's fault, except a member's.
func TestGossipBlockKnownBad(t *testing.T) {
	g := newGossipGate(t)
	member, other := peer.ID("a member"), peer.ID("another peer")
	g.s.SetMemberPeers([]peer.ID{member}, nil)
	bad, child := g.header(5, gossipGateGas), g.header(6, gossipGateGas)
	parent := types.Hash{0xbb}
	child.ParentHash = parent
	child = block.CopyHeader(child)
	g.names.views[child.Hash()] = 6
	g.s.setBadBlock(context.Background(), bad.Hash())
	g.s.setBadBlock(context.Background(), parent)
	count := func() float64 { return metricValue(gossipBlocksNotTaken.WithLabelValues("known bad")) }
	before := count()
	for _, pid := range []peer.ID{member, other} {
		require.Equal(t, pubsub.ValidationIgnore, g.send(pid, bad))
		require.Equal(t, pubsub.ValidationIgnore, g.send(pid, child))
	}
	require.Equal(t, before+4, count())
	require.True(t, g.s.hasBadBlock(child.Hash()))

	require.Equal(t, pubsub.ValidationIgnore, g.sendWire(member, []byte{0xff, 0xff}))
	require.Equal(t, pubsub.ValidationReject, g.sendWire(other, []byte{0xff, 0xff}))
}

// slowBodyChain holds the check of a wrong body until the test lets it go.
type slowBodyChain struct {
	gossipGateChain
	in, hold chan struct{}
}

func (c slowBodyChain) CheckBlockBody(b block.IBlock) error {
	err := c.boundChain.CheckBlockBody(b)
	if err != nil {
		c.in <- struct{}{}
		<-c.hold
	}
	return err
}

// TestGossipBodyPlaces: wrong bodies under one good header keep only the peer busy
// that passes them on. It has one of them in the check and a few that wait; the
// right body is taken from another peer meanwhile.
func TestGossipBodyPlaces(t *testing.T) {
	g := newGossipGate(t)
	c := slowBodyChain{gossipGateChain{newBoundChain(boundRoot)}, make(chan struct{}, 10), make(chan struct{})}
	g.s.cfg.chain = c
	busy, other := peer.ID("a peer"), peer.ID("another peer")
	h := g.header(5, gossipGateGas)
	const copies = 10
	results := make(chan pubsub.ValidationResult, copies)
	for i := range copies {
		enc, err := rlp.EncodeToBytes([]interface{}{h, [][]byte{}, []*block.Verify{}, []*block.Reward{{Amount: uint256.NewInt(uint64(i + 1))}}})
		require.NoError(t, err)
		go func() { results <- g.sendRaw(busy, enc) }()
	}
	<-c.in
	for range copies - maxGossipSealWaiting {
		require.Equal(t, pubsub.ValidationIgnore, <-results)
	}
	require.Empty(t, c.in, "two bodies of one peer in the check")
	require.Contains(t, g.s.gaveWay.list(), h.Hash())

	require.Equal(t, pubsub.ValidationAccept, g.send(other, h))

	close(c.hold)
	refused := 0
	for range maxGossipSealWaiting {
		if <-results == pubsub.ValidationReject {
			refused++
		}
	}
	require.Equal(t, 1, refused)
	require.Empty(t, g.s.gossipSeals.peers)
}

// TestBodyWorkOfAllPeers: a few bodies are decoded at one time over all peers, by
// topic and by push together.
func TestBodyWorkOfAllPeers(t *testing.T) {
	g := newGossipGate(t)
	c := slowBodyChain{gossipGateChain{newBoundChain(boundRoot)}, make(chan struct{}, 100), make(chan struct{})}
	g.s.cfg.chain = c
	g.s.ctx = context.Background()
	member := func(i int) peer.ID { return peer.ID(fmt.Sprint("member ", i)) }
	const busyPeers = 5
	var ids []peer.ID
	for i := range busyPeers + 1 {
		ids = append(ids, member(i))
	}
	g.s.SetMemberPeers(ids, nil)
	h := g.header(5, gossipGateGas)
	wrong, err := rlp.EncodeToBytes([]interface{}{h, [][]byte{}, []*block.Verify{}, []*block.Reward{{Amount: uint256.NewInt(1)}}})
	require.NoError(t, err)
	running := func(want int) {
		t.Helper()
		require.Eventually(t, func() bool { return len(c.in) >= want }, 5*time.Second, time.Millisecond)
		settle()
		require.Len(t, c.in, want)
	}
	var wg gosync.WaitGroup
	for i := range busyPeers {
		wg.Go(func() { g.sendRaw(member(i), wrong) })
	}
	running(maxOtherBodyWork)
	for i := range busyPeers {
		wg.Go(func() {
			from, to := newFakeStreamPair(member(i), "me")
			go func() { _ = writeEncodedBlockChunk(from, types.Hash{}, boundRoot, wrong) }()
			g.s.blockPushStreamHandler(to)
		})
	}
	running(maxOtherBodyWork)

	// The block of a member that waits gives way when its time is over.
	good := g.header(7, gossipGateGas)
	enc, err := rlp.EncodeToBytes([]interface{}{good, [][]byte{}, []*block.Verify{}, []*block.Reward{}})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res, _ := g.s.validateBlockPubSub(ctx, member(busyPeers), g.message(g.wire(enc)))
	require.Equal(t, pubsub.ValidationIgnore, res)
	require.Contains(t, g.s.gaveWay.list(), good.Hash())

	go func() {
		for range c.in {
		}
	}()
	close(c.hold)
	wg.Wait()
	require.Equal(t, pubsub.ValidationAccept, g.send(member(busyPeers), good))
	require.Empty(t, g.s.gossipSeals.peers)
}

// countedNamer counts what the gate asks for.
type countedNamer struct {
	*boundNamer
	views, windows int
}

func (n *countedNamer) HeaderView(h block.IHeader) (uint64, bool) {
	n.views++
	return n.boundNamer.HeaderView(h)
}

func (n *countedNamer) GossipViewWindow(h block.IHeader) (low, sure, high uint64) {
	n.windows++
	return n.boundNamer.GossipViewWindow(h)
}

// TestGossipHeaderCheapFirst: the length of the extra data and the gas limit
// decide before the header is decoded further or hashed, and the window is asked
// for once.
func TestGossipHeaderCheapFirst(t *testing.T) {
	g := newGossipGate(t)
	n := &countedNamer{boundNamer: g.names}
	g.s.cfg.blockImportNotifier = n
	long := block.CopyHeader(g.header(5, gossipGateGas))
	long.Extra = make([]byte, hotstuff.MaxProfile1ExtraLen+1)
	require.Equal(t, pubsub.ValidationReject, g.send("a peer", long))
	require.Equal(t, pubsub.ValidationReject, g.send("a peer", g.header(6, gossipGateGas+1)))
	require.Zero(t, n.views)
	require.Equal(t, pubsub.ValidationAccept, g.send("a peer", g.header(7, gossipGateGas)))
	require.Equal(t, 1, n.windows)
}

// TestGossipHeaderBeforeBody: the header is judged although the message is cut
// off behind it, and one that is no header isn't read to its end.
func TestGossipHeaderBeforeBody(t *testing.T) {
	g := newGossipGate(t)
	bad := g.header(6, gossipGateGas)
	g.names.badSeal[bad.Hash()] = true
	enc, err := rlp.EncodeToBytes([]interface{}{bad, [][]byte{make([]byte, 200_000)}, []*block.Verify{}, []*block.Reward{}})
	require.NoError(t, err)
	_, err = g.s.validateBlockPubSub(context.Background(), "a peer", g.message(literalSnappy(enc)[:50_000]))
	require.ErrorContains(t, err, "bad seal")

	noHeader, err := rlp.EncodeToBytes([]interface{}{[][]byte{make([]byte, maxHeaderBytes)}})
	require.NoError(t, err)
	_, err = g.s.validateBlockPubSub(context.Background(), "a peer", g.message(g.wire(noHeader)))
	require.ErrorContains(t, err, "no header in the block")
}

// certNamer has a header window that a certificate extends.
type certNamer struct {
	*boundNamer
	seals, certs int
	good         bool
}

func (n *certNamer) GossipViewWindow(block.IHeader) (low, sure, high uint64) {
	return 0, n.first + 50, math.MaxUint64 - 1
}

func (n *certNamer) UnaskedViewLimit(block.IHeader) uint64 {
	n.certs++
	if n.good {
		return math.MaxUint64 - 1
	}
	return n.first + 50
}

func (n *certNamer) CheckBlockSeal(h block.IHeader) error {
	n.seals++
	return n.boundNamer.CheckBlockSeal(h)
}

// TestSealBeforeCertificate: the certificate in a header is looked at only under
// the right seal, only when the view needs it, and once. A header that it didn't
// lead to is judged again when this node's view has come near.
func TestSealBeforeCertificate(t *testing.T) {
	g := newGossipGate(t)
	n := &certNamer{boundNamer: g.names}
	g.s.cfg.blockImportNotifier = n
	pid := peer.ID("a peer")

	unsealed := g.header(100, gossipGateGas)
	g.names.badSeal[unsealed.Hash()] = true
	require.Equal(t, pubsub.ValidationReject, g.send(pid, unsealed))
	require.Equal(t, 1, n.seals)
	require.Zero(t, n.certs)

	require.Equal(t, pubsub.ValidationAccept, g.send(pid, g.header(55, gossipGateGas)))
	require.Zero(t, n.certs)

	far := g.header(101, gossipGateGas)
	require.Equal(t, pubsub.ValidationIgnore, g.send(pid, far))
	require.Equal(t, pubsub.ValidationIgnore, g.send(pid, far))
	require.Equal(t, 1, n.certs)
	require.Equal(t, 3, n.seals)
	g.names.first = 60
	require.Equal(t, pubsub.ValidationAccept, g.send(pid, far))
	require.Equal(t, 1, n.certs)

	n.good = true
	require.Equal(t, pubsub.ValidationAccept, g.send(pid, g.header(1000, gossipGateGas)))
	require.Equal(t, 2, n.certs)
}

// TestLeaderPushHasItsOwnPlaces: the leader's own block, pushed by the member
// that leads the view, is judged while the other blocks of that member fill every
// place, turn and check there is for them.
func TestLeaderPushHasItsOwnPlaces(t *testing.T) {
	g := newGossipGate(t) // view 5, led by validator 1
	leader, unlisted := peer.ID("the leader"), peer.ID("no index")
	g.s.SetMemberPeers([]peer.ID{leader, unlisted}, map[peer.ID]int{leader: 1})
	seals := &g.s.gossipSeals
	for _, pid := range []peer.ID{leader, unlisted} {
		for _, lane := range []blockLane{laneTopic, lanePush} {
			for i := range maxGossipSealWaiting {
				place, ok := seals.enter(laneKey{pid, lane})
				require.True(t, ok)
				if i == 0 {
					require.True(t, place.wait(context.Background()))
				}
			}
		}
	}
	for _, lane := range []blockLane{laneTopic, lanePush} {
		for range cap(seals.slots[lane]) {
			seals.slots[lane] <- struct{}{}
		}
	}
	require.NoError(t, pushCheck(g.s, leader, g.header(5, gossipGateGas)))
	// Another leader's block, or one of a view that isn't near, has none.
	require.ErrorIs(t, pushCheck(g.s, leader, g.header(6, gossipGateGas)), errHeaderNotTaken)
	require.ErrorIs(t, pushCheck(g.s, unlisted, g.header(5, gossipGateGas)), errHeaderNotTaken)
	g.names.first = 11
	require.ErrorIs(t, pushCheck(g.s, leader, g.header(9, gossipGateGas)), errHeaderNotTaken)
	g.names.first = 8 // its view is the next one
	require.NoError(t, pushCheck(g.s, leader, g.header(9, gossipGateGas)))
}

// TestPushHeaderBeforeBody: a pushed block whose header isn't taken is not read
// to its end, and its hash is noted when it only gave way.
func TestPushHeaderBeforeBody(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(1000, b)
	body := make([]byte, 900<<10) // under the default cap of a chunk
	_, _ = rand.Read(body)
	data, err := rlp.EncodeToBytes([]interface{}{b.Header(), [][]byte{body}, []*block.Verify{}, []*block.Reward{}})
	require.NoError(t, err)
	from, to := newFakeStreamPair("me", "leader")
	written := make(chan error, 1)
	go func() { written <- writeEncodedBlockChunk(from, types.Hash{}, b, data) }()
	x.s.blockPushStreamHandler(to)
	require.Error(t, <-written, "the whole block was read")
	require.Contains(t, x.s.gaveWay.list(), b.Hash())
	require.Empty(t, x.s.gossipSeals.peers)
	require.Empty(t, x.s.pushReads.by)
}

// busyEngine takes no notice of a header until the test lets it go.
type busyEngine struct {
	*boundNamer
	told, free chan struct{}
}

func (n *busyEngine) NotifyBlockHeaderKnown(types.Hash, types.Hash, uint64) {
	n.told <- struct{}{}
	<-n.free
}

// TestPushReadWhileEngineBusy: a pushed block is read to its end, and its place
// given back, while the engine takes no notice.
func TestPushReadWhileEngineBusy(t *testing.T) {
	x := newBoundNet(t)
	n := &busyEngine{boundNamer: x.n, told: make(chan struct{}, 1), free: make(chan struct{})}
	x.s.SetBlockImportNotifier(n)
	b := family(1)[0]
	x.view(10, b)
	data := filledBlock(t, b, 900<<10)
	from, to := newFakeStreamPair("me", "leader")
	written, done := make(chan error, 1), make(chan struct{})
	go func() { written <- writeEncodedBlockChunk(from, types.Hash{}, b, data) }()
	go func() { defer close(done); x.s.blockPushStreamHandler(to) }()
	<-n.told
	select {
	case err := <-written:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Error("the stream isn't read while the engine is busy")
	}
	x.s.gossipSeals.mu.Lock()
	require.Empty(t, x.s.gossipSeals.peers)
	x.s.gossipSeals.mu.Unlock()
	close(n.free)
	<-done
	require.True(t, x.has(b))
}

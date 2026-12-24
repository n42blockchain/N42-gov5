// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"fmt"
	gosync "sync"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/peers"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/params"
)

// boundNamer is a consensus layer whose views, seals and names the test sets.
type boundNamer struct {
	syncUFakeNotifier
	mu          gosync.Mutex
	views       map[types.Hash]uint64
	names       map[types.Hash]bool // true: by a certificate
	badSeal     map[types.Hash]bool
	proposed    map[types.Hash]uint64 // the view of a proposal; none: the current one
	first, last uint64
	low         uint64              // the lowest header view passed on from the topic
	checked     map[types.Hash]bool // votes may leave for these
	changed     func()
	onSeal      func() // called by CheckBlockSeal
}

func (n *boundNamer) HeaderView(h block.IHeader) (uint64, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.views[h.Hash()], true
}
func (n *boundNamer) UnaskedViewLimit(block.IHeader) uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.first + 50
}
func (n *boundNamer) GossipViewWindow(block.IHeader) (low, sure, high uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.low, n.first + 50, n.first + 50
}

// LeaderIndex: validator view%4 leads view.
func (n *boundNamer) LeaderIndex(view uint64) (int, bool) { return int(view % 4), true }
func (n *boundNamer) NamedBlock(h types.Hash) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.names[h]
	return ok
}

// ProposedIn: what is named by a proposal is named in the current view, unless the
// test sets another one.
func (n *boundNamer) ProposedIn(h types.Hash) (uint64, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if v, ok := n.proposed[h]; ok {
		return v, true
	}
	certified, ok := n.names[h]
	return n.first, ok && !certified
}
func (n *boundNamer) CertifiedBlock(h types.Hash) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.names[h]
}
func (n *boundNamer) NearViews() (uint64, uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.first, n.last
}
func (n *boundNamer) CheckBlockProposer(block.IHeader) error { return nil }
func (n *boundNamer) CheckBlockSeal(h block.IHeader) error {
	if n.onSeal != nil {
		n.onSeal()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.badSeal[h.Hash()] {
		return errors.New("bad seal")
	}
	return nil
}
func (n *boundNamer) WatchNamedBlocks(f func()) bool { n.changed = f; return true }
func (n *boundNamer) NotifyBlockChecked(h, _ types.Hash) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.checked[h] = true
}

// name is what a proposal does, certify what a certificate does; quietly
// leaves the notice out.
func (n *boundNamer) name(b block.IBlock)    { n.quietly(b, false); n.changed() }
func (n *boundNamer) certify(b block.IBlock) { n.quietly(b, true); n.changed() }
func (n *boundNamer) quietly(b block.IBlock, certified bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.names[b.Hash()] = certified || n.names[b.Hash()]
}
func (n *boundNamer) enter(first, last uint64) {
	n.mu.Lock()
	n.first, n.last = first, last
	n.mu.Unlock()
	n.changed()
}

// boundChain executes any block whose parent it holds, one at a time. As the
// real chain does, it queues another one, returns no error, and runs it after
// its parent.
type boundChain struct {
	common.IBlockChain
	importLock gosync.Mutex // the one slot
	mu         gosync.Mutex
	stored     map[types.Hash]block.IBlock
	inserts    map[types.Hash]int
	checks     map[types.Hash]int
	order      []types.Hash
	future     map[types.Hash]block.IBlock
	standing   int                 // at the import lock or behind it
	peak       int                 // the most that ever stood there
	idle       map[types.Hash]bool // stored, not applied
	hold       chan struct{}       // when set, an import waits for one receive
	badHeader  map[types.Hash]bool
	wrong      int // copies with a wrong body that reached the import or the check
}

func newBoundChain(root block.IBlock) *boundChain {
	return &boundChain{stored: map[types.Hash]block.IBlock{root.Hash(): root}, inserts: map[types.Hash]int{}, future: map[types.Hash]block.IBlock{},
		idle: map[types.Hash]bool{}, checks: map[types.Hash]int{}, badHeader: map[types.Hash]bool{}}
}

func (c *boundChain) Config() *params.ChainConfig {
	return &params.ChainConfig{N42Profile: params.N42Profile1}
}
func (c *boundChain) GetHeaderByHash(h types.Hash) (block.IHeader, error) {
	if b, _ := c.GetBlockByHash(h); b != nil {
		return b.Header(), nil
	}
	return nil, nil
}
func (c *boundChain) GetBlockByHash(h types.Hash) (block.IBlock, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stored[h], nil
}
func (c *boundChain) HasBlock(h types.Hash, _ uint64) bool {
	b, _ := c.GetBlockByHash(h)
	return b != nil
}
func (c *boundChain) HasAppliedBlock(h types.Hash, _ uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.appliedLocked(h)
}
func (c *boundChain) appliedLocked(h types.Hash) bool { return c.stored[h] != nil && !c.idle[h] }
func (c *boundChain) DB() kv.RwDB                     { return nil }
func (c *boundChain) CurrentBlock() block.IBlock      { return boundRoot }
func (c *boundChain) GenesisBlock() block.IBlock      { return (&syncTBlockByHashChain{}).GenesisBlock() }
func (c *boundChain) AddFutureBlock(b block.IBlock) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.future[b.Hash()] = b
	return nil
}
func (c *boundChain) queued() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.future)
}
func (c *boundChain) CheckBlockHeader(h block.IHeader) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stored[h.(*block.Header).ParentHash] == nil {
		return consensus.ErrUnknownAncestor
	}
	if c.badHeader[h.Hash()] {
		return errors.New("bad header")
	}
	return nil
}

// CheckBlockBody: the headers here commit to no rewards.
func (c *boundChain) CheckBlockBody(b block.IBlock) error {
	if len(b.Body().Reward()) > 0 {
		return errors.New("wrong body")
	}
	return nil
}
func (c *boundChain) CheckDeferredBlock(b block.IBlock) (bool, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.CheckBlockBody(b) != nil {
		c.wrong++
		return true, false, errors.New("wrong body")
	}
	if c.stored[b.ParentHash()] == nil {
		return true, true, consensus.ErrUnknownAncestor // costs nothing yet
	}
	c.checks[b.Hash()]++
	if c.badHeader[b.Hash()] {
		return true, false, errors.New("bad header")
	}
	return true, false, nil
}
func (c *boundChain) InsertChain(bs []block.IBlock) (int, error) {
	b := bs[0]
	c.mu.Lock()
	c.standing++
	c.peak = max(c.peak, c.standing)
	hold := c.hold
	c.mu.Unlock()
	c.importLock.Lock()
	defer c.importLock.Unlock()
	if hold != nil {
		<-hold
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.standing--
	if c.CheckBlockBody(b) != nil {
		c.wrong++
		return 0, errors.New("wrong body")
	}
	switch {
	case c.appliedLocked(b.Hash()):
		return 1, nil // known
	case !c.appliedLocked(b.ParentHash()):
		c.future[b.Hash()] = b
		return 1, nil
	case c.badHeader[b.Hash()]:
		return 0, errors.New("bad header")
	}
	c.storeLocked(b)
	return 1, nil
}

func (c *boundChain) storeLocked(b block.IBlock) {
	c.stored[b.Hash()] = b
	delete(c.idle, b.Hash())
	c.inserts[b.Hash()]++
	c.order = append(c.order, b.Hash())
	delete(c.future, b.Hash())
	for _, child := range c.future {
		if child.ParentHash() == b.Hash() {
			c.storeLocked(child)
		}
	}
}

// executed counts the blocks that cost execution, by either kind of work.
func (c *boundChain) executed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	all := map[types.Hash]bool{}
	for h := range c.checks {
		all[h] = true
	}
	for h := range c.inserts {
		all[h] = true
	}
	return len(all)
}

var boundRoot = harnessBlock(types.Hash{1}, 99, 0)

// sibling returns the i-th block on parent.
func sibling(parent block.IBlock, i int) *block.Block {
	b := harnessBlock(parent.Hash(), parent.Number64().Uint64()+1, 0)
	h := block.CopyHeader(b.Header().(*block.Header))
	h.GasUsed = uint64(i)
	h.Difficulty = uint256.NewInt(1)
	return block.NewBlock(h, nil).(*block.Block)
}

// boundNet is a member in view 10 of tenure 8 (near: 10..23).
type boundNet struct {
	t     *testing.T
	s     *Service
	c     *boundChain
	n     *boundNamer
	peer  *boundChain // what the one connected peer serves by hash
	asked chan types.Hash
}

func newBoundNet(t *testing.T) *boundNet {
	t.Helper()
	x := &boundNet{t: t, c: newBoundChain(boundRoot), peer: newBoundChain(boundRoot), asked: make(chan types.Hash, 100),
		n: &boundNamer{views: map[types.Hash]uint64{}, names: map[types.Hash]bool{}, badSeal: map[types.Hash]bool{},
			checked: map[types.Hash]bool{}, first: 10, last: 23}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	svc := func(c common.IBlockChain) (*Service, *fakeP2P) {
		s, fp := gateService(t, gateChain{}, nil)
		s.ctx, s.cfg.chain = ctx, c
		return s, fp
	}
	remote, rp := svc(x.peer)
	topic := p2p.RPCBlockByHashTopicV1 + rp.Encoding().ProtocolSuffix()
	rp.SetStreamHandler(topic, func(st network.Stream) {
		x.asked <- types.Hash{}
		remote.blockByHashStreamHandler(st)
	})
	s, fp := svc(x.c)
	x.s = s
	ai := peer.AddrInfo{ID: rp.realHost.ID(), Addrs: rp.realHost.Addrs()}
	if err := fp.realHost.Connect(ctx, ai); err != nil {
		t.Fatal(err)
	}
	fp.peerStatus.Add(nil, ai.ID, ai.Addrs[0], network.DirOutbound)
	fp.peerStatus.SetConnectionState(ai.ID, peers.PeerConnected)
	s.SetBlockImportNotifier(x.n)
	if !s.UnnamedBlocksBounded() {
		t.Fatal("no gate on a profile-1 chain")
	}
	return x
}

func (x *boundNet) view(v uint64, bs ...*block.Block) {
	x.n.mu.Lock()
	defer x.n.mu.Unlock()
	for _, b := range bs {
		x.n.views[b.Hash()] = v
	}
}
func (x *boundNet) serve(bs ...*block.Block) {
	x.peer.mu.Lock()
	defer x.peer.mu.Unlock()
	for _, b := range bs {
		x.peer.stored[b.Hash()] = b
	}
}
func (x *boundNet) push(b *block.Block) {
	x.s.observeCatchUpBlock(b.Hash(), b.Number64().Uint64())
	x.s.handlePushedBlock(b, false)
}
func (x *boundNet) gossip(b *block.Block) { _ = x.s.blockSubscriber(context.Background(), b) }
func (x *boundNet) has(b *block.Block) bool {
	return x.c.HasBlock(b.Hash(), 0)
}
func (x *boundNet) wait(what string, f func() bool) {
	x.t.Helper()
	for end := time.Now().Add(5 * time.Second); !f(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			x.t.Fatalf("not reached: %s", what)
		}
	}
}
func settle() { time.Sleep(250 * time.Millisecond) }

func (x *boundNet) checked(b *block.Block) bool {
	x.n.mu.Lock()
	defer x.n.mu.Unlock()
	return x.n.checked[b.Hash()]
}

func family(n int) (bs []*block.Block) {
	for i := range n {
		bs = append(bs, sibling(boundRoot, i))
	}
	return bs
}

// Several blocks of one view: the first is executed, the others wait until
// named. One whose body was dropped is fetched then.
func TestUnnamedOnePerView(t *testing.T) {
	for _, road := range []string{"push", "gossip", "mixed"} {
		t.Run(road, func(t *testing.T) {
			x := newBoundNet(t)
			bs := family(5)
			x.view(10, bs...)
			var wg gosync.WaitGroup
			for i, b := range bs[:4] {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if road == "push" || road == "mixed" && i%2 == 0 {
						x.push(b)
					} else {
						x.gossip(b)
					}
				}()
			}
			wg.Wait()
			last := bs[4]
			x.push(last)
			settle()
			if n := x.c.executed(); n != 1 || x.has(last) {
				t.Fatalf("%d blocks executed, last %v", n, x.has(last))
			}
			g := x.s.unnamed.Load()
			g.mu.Lock()
			waiting, dropped := len(g.waiting), len(g.dropped)
			g.mu.Unlock()
			if waiting != 2 || dropped != 2 {
				t.Fatalf("%d wait, %d dropped", waiting, dropped)
			}
			h := last.Hash()
			if x.s.hasBadBlock(h) {
				t.Fatal("a dropped block was marked bad")
			}
			if _, ok := x.s.refusedForView[h]; ok {
				t.Fatal("a dropped block stands among the refused")
			}
			x.serve(last)
			x.n.name(last)
			x.wait("the named block", func() bool { return x.has(last) && x.checked(last) })
			settle()
			if n := x.c.executed(); n != 2 {
				t.Fatalf("%d blocks executed, want 2", n)
			}
		})
	}
}

// The engine's own request for a dropped block goes through at once.
func TestUnnamedDroppedIsFetchedForTheEngine(t *testing.T) {
	x := newBoundNet(t)
	bs := family(5)
	x.view(10, bs...)
	for _, b := range bs {
		x.push(b)
	}
	x.serve(bs[4])
	x.s.FetchProposedBlock(bs[4].Hash(), 10)
	x.wait("the proposed block", func() bool { return x.has(bs[4]) })
	// One that waits is taken from there: nobody is asked.
	for len(x.asked) > 0 {
		<-x.asked
	}
	x.s.FetchProposedBlock(bs[1].Hash(), 10)
	x.wait("the waiting block", func() bool { return x.has(bs[1]) && x.checked(bs[1]) })
	if len(x.asked) != 0 {
		t.Fatal("a body that was here was fetched")
	}
}

// Blocks of views that are not near wait until they are named.
func TestUnnamedFarViews(t *testing.T) {
	x := newBoundNet(t)
	bs := family(3)
	x.view(24, bs[0])
	x.view(9, bs[1])
	x.view(23, bs[2])
	for _, b := range bs {
		x.push(b)
	}
	settle()
	if x.has(bs[0]) || x.has(bs[1]) || !x.has(bs[2]) {
		t.Fatalf("beyond E %v, below C %v, at E %v", x.has(bs[0]), x.has(bs[1]), x.has(bs[2]))
	}
	x.n.name(bs[1])
	x.n.name(bs[0])
	x.wait("both", func() bool { return x.has(bs[0]) && x.has(bs[1]) })
}

// A block that waits because its view is far runs when the view comes near.
func TestUnnamedRunsWhenNear(t *testing.T) {
	x := newBoundNet(t)
	b := sibling(boundRoot, 0)
	x.view(24, b)
	x.push(b)
	if x.has(b) {
		t.Fatal("executed beyond E")
	}
	x.n.enter(16, 31)
	x.wait("the block", func() bool { return x.has(b) })
}

// A proposal of view C names a block built in an earlier view.
func TestNamedBelowCurrentView(t *testing.T) {
	x := newBoundNet(t)
	b := sibling(boundRoot, 0)
	x.view(8, b)
	x.push(b)
	if x.has(b) {
		t.Fatal("executed before it was named")
	}
	x.n.name(b)
	x.wait("the block", func() bool { return x.has(b) && x.checked(b) })
	// Named first, pushed later.
	later := sibling(boundRoot, 1)
	x.view(7, later)
	x.n.name(later)
	x.push(later)
	if !x.has(later) {
		t.Fatal("a named block was held")
	}
}

// A block that fails the gate takes no place; one that fails later does.
func TestUnnamedFailureTakesNoPlace(t *testing.T) {
	x := newBoundNet(t)
	bs := family(4)
	x.view(10, bs...)
	x.n.badSeal[bs[0].Hash()] = true
	x.c.badHeader[bs[1].Hash()] = true
	for i, b := range bs {
		x.push(b)
		if x.has(b) != (i == 2) {
			t.Fatalf("block %d executed %v", i, x.has(b))
		}
	}
	if x.c.executed() != 1 {
		t.Fatalf("%d executed", x.c.executed())
	}
	g := x.s.unnamed.Load()
	g.check = func(block.IHeader) error { return nil }
	bad, good := sibling(boundRoot, 10), sibling(boundRoot, 11)
	x.view(11, bad, good)
	x.c.badHeader[bad.Hash()] = true
	x.push(bad)
	x.push(good)
	if x.has(good) {
		t.Fatal("the place of a view was given twice")
	}
}

// With an unnamed block at the lock a named one waits for that one only.
func TestNamedWaitsForOneAtMost(t *testing.T) {
	x := newBoundNet(t)
	x.c.hold = make(chan struct{})
	bs := family(28)
	for i, b := range bs {
		x.view(10+uint64(i)%14, b)
		go x.push(b)
	}
	settle()
	named := sibling(boundRoot, 100)
	x.view(10, named)
	x.n.mu.Lock()
	x.n.names[named.Hash()] = false
	x.n.mu.Unlock()
	go x.push(named)
	settle()
	x.c.mu.Lock()
	standing := x.c.standing
	x.c.mu.Unlock()
	if standing != 2 {
		t.Fatalf("%d stand at the lock, want the named one and one more", standing)
	}
	x.c.hold <- struct{}{}
	x.c.hold <- struct{}{}
	x.wait("the named block", func() bool { return x.has(named) })
	close(x.c.hold)
	settle()
	// Views 10 to 23 and the named one; bodies of the farthest gave way.
	x.c.mu.Lock()
	peak := x.c.peak
	x.c.mu.Unlock()
	if n := x.c.executed(); peak > 2 || n > 15 || n < 8 {
		t.Fatalf("%d stood at the lock, %d executed", peak, n)
	}
}

// The lock serves in no order: the next unnamed block does not go to it
// while an import stands there that has waited for one already.
func TestNextUnnamedLetsOthersFirst(t *testing.T) {
	x := newBoundNet(t)
	x.c.hold = make(chan struct{})
	bs := family(2)
	x.view(10, bs[0])
	x.view(11, bs[1])
	go x.push(bs[0])
	x.wait("the first at the lock", func() bool { x.c.mu.Lock(); defer x.c.mu.Unlock(); return x.c.standing == 1 })
	leave := x.s.unnamed.Load().enter() // a named import waits behind it
	go x.push(bs[1])
	x.c.hold <- struct{}{}
	x.wait("the first", func() bool { return x.has(bs[0]) })
	settle()
	x.c.mu.Lock()
	standing := x.c.standing
	x.c.mu.Unlock()
	if standing != 0 {
		t.Fatal("a second unnamed block went ahead of the named import")
	}
	leave()
	close(x.c.hold)
	x.wait("the second", func() bool { return x.has(bs[1]) })
}

// A block that is named while it runs frees the unnamed slot at once.
func TestNamedWhileRunning(t *testing.T) {
	x := newBoundNet(t)
	x.c.hold = make(chan struct{})
	defer close(x.c.hold)
	bs := family(2)
	x.view(10, bs[0])
	x.view(11, bs[1])
	go x.push(bs[0])
	x.wait("the first", func() bool { x.c.mu.Lock(); defer x.c.mu.Unlock(); return x.c.standing == 1 })
	go x.push(bs[1])
	settle()
	x.c.mu.Lock()
	peak := x.c.peak
	x.c.mu.Unlock()
	if peak != 1 {
		t.Fatal("two unnamed blocks at the lock")
	}
	x.n.name(bs[0])
	x.wait("the second", func() bool { x.c.mu.Lock(); defer x.c.mu.Unlock(); return x.c.standing == 2 })
}

// The view of a timeout is left with its place used; the
// next leader's block starts at once, also before this member moved.
func TestUnnamedNextLeaderStartsAtOnce(t *testing.T) {
	x := newBoundNet(t)
	bs := family(6)
	x.view(10, bs[:4]...)
	x.view(16, bs[4])
	x.view(17, bs[5])
	for _, b := range bs[:4] {
		x.push(b)
	}
	x.push(bs[4]) // the timeout certificate has not come yet
	if !x.has(bs[4]) {
		t.Fatal("the next leader's block waits")
	}
	x.n.enter(16, 31)
	x.push(bs[5])
	x.wait("the next leader's second block", func() bool { return x.has(bs[5]) })
	// Where near ends with the present tenure it waits.
	y := newBoundNet(t)
	y.n.enter(10, 15)
	y.view(16, bs[4])
	y.push(bs[4])
	if y.has(bs[4]) {
		t.Fatal("executed beyond near")
	}
}

// Two copies of a block that arrive together: the one that finds the other in
// the slot is not counted as waiting. A block of a far view is.
func TestSecondCopyIsNotCountedAsWaiting(t *testing.T) {
	x := newBoundNet(t)
	bs := family(2)
	x.view(10, bs[0])
	x.view(40, bs[1])
	g := x.s.unnamed.Load()
	var both gosync.WaitGroup
	both.Add(2)
	x.n.onSeal = func() { both.Done(); both.Wait() }
	check, goOn := g.check, make(chan struct{})
	g.check = func(h block.IHeader) error { <-goOn; return check(h) }
	before := metricValue(unnamedWaiting)
	done := make(chan struct{}, 2)
	go func() { x.push(bs[0]); done <- struct{}{} }()
	go func() { x.gossip(bs[0]); done <- struct{}{} }()
	<-done // the second copy; the first one is held in its check
	if n := metricValue(unnamedWaiting) - before; n != 0 {
		t.Errorf("%v blocks counted as waiting, want 0", n)
	}
	close(goOn)
	<-done
	x.wait("the execution", func() bool { return x.has(bs[0]) })
	x.n.onSeal = nil
	x.push(bs[1])
	if n := metricValue(unnamedWaiting) - before; n != 1 {
		t.Errorf("%v blocks counted as waiting, want the one of the far view", n)
	}
}

// Two sealed headers of a view: one pair, and the check of the named one
// is reported, so that its vote leaves.
func TestSealPairIsKept(t *testing.T) {
	x := newBoundNet(t)
	bs := family(3)
	x.view(10, bs...)
	for _, b := range bs {
		x.push(b)
		x.gossip(b)
	}
	pairs := x.s.SealedTwice()
	if len(pairs) != 1 || pairs[0].View != 10 || pairs[0].First.Header.Hash() != bs[0].Hash() ||
		pairs[0].Second.Header.Hash() != bs[1].Hash() || pairs[0].Second.At.Before(pairs[0].First.At) {
		t.Fatalf("pairs %+v", pairs)
	}
	x.n.name(bs[1])
	x.wait("the check of the named block", func() bool { return x.checked(bs[1]) })
	if x.s.hasBadBlock(bs[0].Hash()) || x.s.hasBadBlock(bs[1].Hash()) || x.s.hasBadBlock(bs[2].Hash()) {
		t.Fatal("a block was refused for the pair")
	}
}

func TestSealPairsBounded(t *testing.T) {
	var p sealPairs
	hdr := func(i int) *block.Header { return sibling(boundRoot, i).Header().(*block.Header) }
	now := time.Now()
	for v := uint64(1); v <= 300; v++ {
		p.note(v, hdr(0), v, now)
		p.note(v, hdr(0), v, now) // the same one is no pair
		p.note(v, hdr(1), v, now)
		p.note(v, hdr(2), v, now)
	}
	if got := p.list(); len(got) != maxSealPairs || got[0].View != 300-maxSealPairs+1 {
		t.Fatalf("%d pairs from view %d", len(got), got[0].View)
	}
	for v := uint64(0); v < 100000; v++ { // a leader may seal for any view
		p.note(v, hdr(0), 300, now)
	}
	if len(p.first)+len(p.done) > sealPairsBehind+sealPairsAhead+1 {
		t.Fatalf("%d views remembered", len(p.first)+len(p.done))
	}
}

// The proposed block of a view is executed also when another one came first;
// what a certificate names later is fetched and executed.
func TestProposedAndCertifiedBlocksOfAView(t *testing.T) {
	x := newBoundNet(t)
	bs := family(5)
	x.view(10, bs...)
	x.n.names[bs[2].Hash()] = false // the first signed proposal
	for _, b := range bs {
		x.push(b)
	}
	settle()
	if n := x.c.executed(); n != 2 || !x.has(bs[0]) || !x.has(bs[2]) {
		t.Fatalf("%d executed", n)
	}
	x.serve(bs[4])
	x.n.certify(bs[4])
	x.wait("the certified block", func() bool { return x.has(bs[4]) })
}

// The second block of a near later view, named by its held proposal.
func TestNamedForLaterViewRunsAtOnce(t *testing.T) {
	x := newBoundNet(t)
	bs := family(3)
	x.view(14, bs...)
	x.push(bs[0])
	x.push(bs[1])
	if x.has(bs[1]) {
		t.Fatal("the second block of the view was executed unnamed")
	}
	x.n.name(bs[1])
	x.wait("the waiting block", func() bool { return x.has(bs[1]) })
	y := newBoundNet(t)
	y.view(14, bs...)
	y.push(bs[0])
	y.n.name(bs[2])
	y.push(bs[2])
	if !y.has(bs[2]) {
		t.Fatal("a named block was held")
	}
}

// A waiting block with an unknown parent fetches nothing and stands in no
// queue; once a certificate names it, its parent comes first.
func TestUnnamedOrphanFetchesNothing(t *testing.T) {
	x := newBoundNet(t)
	parent := sibling(boundRoot, 0)
	child := sibling(parent, 0)
	x.view(10, parent)
	x.view(11, child)
	x.serve(parent)
	x.push(child)
	x.gossip(child)
	settle()
	if len(x.asked) != 0 || x.c.queued() != 0 || x.c.executed() != 0 {
		t.Fatalf("%d fetches, %d queued, %d executed", len(x.asked), x.c.queued(), x.c.executed())
	}
	x.n.certify(child)
	x.wait("both", func() bool { return x.has(parent) && x.has(child) })
	if len(x.asked) == 0 {
		t.Fatal("the parent was not fetched")
	}
}

// Waiting ancestors of a certified block run before it.
func TestNamedAncestorsRunFirst(t *testing.T) {
	x := newBoundNet(t)
	other := family(5)
	a := sibling(boundRoot, 7)
	b := sibling(a, 7)
	c := sibling(b, 7)
	for i, w := range []*block.Block{a, b, c} {
		x.view(10+uint64(i), w, other[i])
	}
	for _, w := range []*block.Block{other[0], other[1], other[2], c, b, a} {
		x.push(w)
	}
	settle()
	if x.has(a) || x.has(b) || x.has(c) {
		t.Fatal("a second block of a view was executed unnamed")
	}
	x.n.certify(c)
	x.wait("the chain", func() bool { return x.has(c) })
	x.c.mu.Lock()
	defer x.c.mu.Unlock()
	if n := len(x.c.order); x.c.order[n-3] != a.Hash() || x.c.order[n-2] != b.Hash() || x.c.order[n-1] != c.Hash() {
		t.Fatal("not in the order of the chain")
	}
}

// A leader's blocks of a tenure, each built on the one
// before, run at once in every order of block and proposal, and a block that
// overtakes its parent runs right after it.
func TestHonestTenureDoesNotWait(t *testing.T) {
	x := newBoundNet(t)
	prev := boundRoot
	for v := uint64(10); v < 24; v++ {
		b := sibling(prev, 0)
		x.view(v, b)
		if v%2 == 0 {
			x.n.name(b)
		}
		x.push(b)
		x.wait(fmt.Sprintf("the block of view %d", v), func() bool { return x.has(b) })
		x.n.name(b)
		prev = b
	}
	x.n.enter(24, 39)
	parent := sibling(prev, 0)
	child := sibling(parent, 0)
	x.view(24, parent)
	x.view(25, child)
	x.c.hold = make(chan struct{})
	go x.push(parent)
	x.wait("the parent at the lock", func() bool { x.c.mu.Lock(); defer x.c.mu.Unlock(); return x.c.standing == 1 })
	x.push(child)
	start := time.Now()
	close(x.c.hold)
	x.wait("the child", func() bool { return x.has(child) })
	if d := time.Since(start); d > parentRetry {
		t.Fatalf("the child started %v after its parent was there", d)
	}
}

// The bodies that wait are bounded, the farthest view out first.
func TestWaitingIsBounded(t *testing.T) {
	x := newBoundNet(t)
	x.c.hold = make(chan struct{})
	defer close(x.c.hold)
	first := sibling(boundRoot, 1000)
	x.view(10, first)
	go x.push(first)
	x.wait("the first at the lock", func() bool { x.c.mu.Lock(); defer x.c.mu.Unlock(); return x.c.standing == 1 })
	n := 0
	for v := uint64(60); v > 10; v-- {
		for range 3 {
			b := sibling(boundRoot, n)
			n++
			x.view(v, b)
			x.push(b)
		}
	}
	g := x.s.unnamed.Load()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.waiting) != maxWaitingBlocks || len(g.dropped) != 150-maxWaitingBlocks || len(g.places) != 1 {
		t.Fatalf("%d wait, %d dropped, %d places", len(g.waiting), len(g.dropped), len(g.places))
	}
	for _, w := range g.waiting {
		if w.view > 18 {
			t.Fatalf("view %d kept", w.view)
		}
	}
	for range 3 * maxDroppedHashes {
		n++
		g.noteDroppedLocked(sibling(boundRoot, n).Hash())
	}
	if len(g.dropped) != maxDroppedHashes {
		t.Fatalf("%d dropped hashes kept", len(g.dropped))
	}
}

// Off profile 1 there is no gate, whatever the notifier offers.
func TestNoGateOffProfile1(t *testing.T) {
	s, _ := gateService(t, gateChain{newHarnessChain(boundRoot)}, nil)
	s.SetBlockImportNotifier(&boundNamer{})
	if s.UnnamedBlocksBounded() {
		t.Fatal("the gate is on")
	}
}

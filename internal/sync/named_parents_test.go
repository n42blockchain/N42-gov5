// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
)

// chainFrom returns n blocks, each on the one before.
func chainFrom(root block.IBlock, n int) (bs []*block.Block) {
	for range n {
		b := sibling(root, 0)
		bs = append(bs, b)
		root = b
	}
	return bs
}

// ran counts the blocks of bs that were executed.
func (x *boundNet) ran(bs []*block.Block) (n int) {
	for _, b := range bs {
		if x.has(b) {
			n++
		}
	}
	return n
}

// A proposal names its own block, not the ancestors.
func TestProposalNamesNoAncestors(t *testing.T) {
	for _, order := range []string{"down, then up", "up"} {
		t.Run(order, func(t *testing.T) {
			x := newBoundNet(t)
			bs := chainFrom(boundRoot, 5)
			x.view(10, bs...)
			x.n.quietly(bs[4], false)
			x.serve(bs...)
			if order != "up" {
				for _, b := range slices.Backward(bs) {
					x.push(b)
				}
			}
			for _, b := range bs {
				x.push(b)
				x.gossip(b)
			}
			settle()
			if n := x.ran(bs); n != 1 || !x.has(bs[0]) {
				t.Fatalf("%d blocks executed, the first %v", n, x.has(bs[0]))
			}
			if len(x.asked) != 0 {
				t.Fatalf("%d fetches on the word of a proposal", len(x.asked))
			}
		})
	}
}

// The same with a proposal in each of several views.
func TestProposalsOfATenureNameNoAncestors(t *testing.T) {
	x := newBoundNet(t)
	bs := chainFrom(boundRoot, 15)
	for i, b := range bs {
		x.view(10+uint64(i/5), b)
		if i%5 == 4 {
			x.n.quietly(b, false)
		}
	}
	for range 2 {
		for _, b := range slices.Backward(bs) {
			x.push(b)
		}
	}
	settle()
	for v := range 3 {
		if n := x.ran(bs[5*v : 5*v+5]); n > 1 {
			t.Fatalf("%d blocks of view %d executed", n, 10+v)
		}
	}
}

// A certificate for the last block of a chain: all of it is fetched and
// executed, whatever became of the bodies before.
func TestCertificateNamesAllAncestors(t *testing.T) {
	for _, bodies := range []string{"missing", "waiting", "dropped"} {
		t.Run(bodies, func(t *testing.T) {
			x := newBoundNet(t)
			bs := chainFrom(boundRoot, 10)
			first := uint64(11)
			if bodies == "waiting" {
				first = 24 // beyond near
			}
			other := family(4)
			for i, b := range bs {
				x.view(first+uint64(i), b)
			}
			x.serve(bs...)
			tip := bs[9]
			switch bodies {
			case "waiting":
				for _, b := range bs {
					x.push(b)
				}
			case "dropped":
				// One view for all, so that the first two others take the room.
				x.view(50, other...)
				for _, b := range other {
					x.push(b)
				}
				g := x.s.unnamed.Load()
				g.mu.Lock()
				for _, b := range bs {
					g.noteDroppedLocked(b.Hash())
				}
				g.mu.Unlock()
			}
			if x.ran(bs) != 0 {
				t.Fatal("setup: executed unnamed")
			}
			if bodies == "missing" {
				x.n.quietly(tip, true)
				x.s.FetchBlockByHash(tip.Hash()) // the engine asks for it
			} else {
				x.n.certify(tip)
			}
			x.wait("the whole chain", func() bool { return x.ran(bs) == 10 })
			if bodies == "waiting" && len(x.asked) != 0 {
				t.Fatal("bodies that were here were fetched")
			}
			x.c.mu.Lock()
			defer x.c.mu.Unlock()
			for i, h := range x.c.order {
				if h != bs[i].Hash() {
					t.Fatal("not the oldest first")
				}
			}
		})
	}
}

// A proposal whose parent this node lacks, justified by the
// parent's certificate, for a new block and for one that keeps the view it was
// built in: the parent is fetched and executed and the check is reported, so
// that the vote leaves.
func TestJustifiedParentIsFetched(t *testing.T) {
	for _, c := range []struct {
		name               string
		parentView, view   uint64
		certifiedLate, ask bool
	}{
		{"new block, pushed", 9, 10, false, false},
		{"new block, asked for", 9, 10, false, true},
		{"proposed again, pushed", 6, 7, false, false},
		{"proposed again, asked for", 6, 7, false, true},
		{"certificate after the body, pushed", 9, 10, true, false},
		{"certificate after the body, asked for", 9, 10, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newBoundNet(t)
			parent := sibling(boundRoot, 0)
			blk := sibling(parent, 0)
			x.view(c.parentView, parent)
			x.view(c.view, blk)
			x.serve(parent, blk)
			if !c.certifiedLate {
				x.n.quietly(parent, true)
			}
			x.n.name(blk)
			if c.ask {
				x.s.FetchProposedBlock(blk.Hash(), 10)
			} else {
				x.push(blk)
			}
			if c.certifiedLate {
				settle()
				if x.has(parent) || c.ask && len(x.asked) != 1 || !c.ask && len(x.asked) != 0 {
					t.Fatalf("the parent was fetched on the word of a proposal (%d fetches)", len(x.asked))
				}
				x.n.certify(parent)
			}
			x.wait("parent and block", func() bool { return x.has(parent) && x.has(blk) })
			if !c.ask {
				x.wait("the check of the block", func() bool { return x.checked(blk) })
			}
		})
	}
}

// A certificate for a proposed block that stands queued for its parent names
// the parent too.
func TestLateCertificateOfAQueuedBlock(t *testing.T) {
	x := newBoundNet(t)
	bs := chainFrom(boundRoot, 3)
	for i, b := range bs {
		x.view(10+uint64(i), b)
	}
	x.serve(bs...)
	x.n.name(bs[2])
	x.push(bs[2])
	settle()
	if len(x.asked) != 0 {
		t.Fatal("fetched on the word of a proposal")
	}
	x.n.certify(bs[2])
	x.wait("the chain", func() bool { return x.ran(bs) == 3 })
}

// The names passed to parents are bounded, and a chain longer than the bound
// still passes them on to its first block.
func TestParentNamesBounded(t *testing.T) {
	x := newBoundNet(t)
	g := x.s.unnamed.Load()
	hash := func(i int) types.Hash { return types.Hash{0xee, byte(i), byte(i >> 8)} }
	x.n.names[hash(0)] = true
	const n = 3 * maxNamedParents
	for i := range n {
		if !g.nameParent(hash(i), hash(i+1)) {
			t.Fatalf("the chain breaks at %d", i)
		}
	}
	if len(g.parents.names) != maxNamedParents || len(g.parents.order) != maxNamedParents {
		t.Fatalf("%d names, %d in order", len(g.parents.names), len(g.parents.order))
	}
	if !g.certified(hash(0)) || !g.certified(hash(n)) || g.named(hash(1)) {
		t.Fatal("the wrong names are kept")
	}
	for i := range 3 * maxWantedParents {
		g.wantParent(types.Hash{1, byte(i)}, types.Hash{2, byte(i)}, func() { t.Error("fetched without a certificate") })
	}
	if len(g.wanted) != maxWantedParents {
		t.Fatalf("%d wanted parents", len(g.wanted))
	}
}

// A named block with a false seal is not executed and names nothing.
func TestFalseSealNamesNothing(t *testing.T) {
	x := newBoundNet(t)
	parent := sibling(boundRoot, 0)
	child := sibling(parent, 0)
	x.view(10, parent)
	x.view(11, child)
	x.n.badSeal[child.Hash()] = true
	x.n.names[child.Hash()] = true
	x.push(child)
	x.gossip(child)
	if x.s.unnamed.Load().named(parent.Hash()) || x.c.queued() != 0 || len(x.asked) != 0 {
		t.Fatal("a block with a false seal went on")
	}
}

// After the service has stopped no header is looked at again.
func TestGateEndsWithTheService(t *testing.T) {
	x := newBoundNet(t)
	g := x.s.unnamed.Load()
	ctx, cancel := context.WithCancel(context.Background())
	g.ctx = ctx
	var checks atomic.Int64
	check := g.check
	g.check = func(h block.IHeader) error { checks.Add(1); return check(h) }
	orphan := sibling(sibling(boundRoot, 1), 0)
	x.view(10, orphan)
	x.push(orphan)
	x.wait("a repeated check", func() bool { return checks.Load() > 1 })
	cancel()
	time.Sleep(parentRetry / 2)
	was := checks.Load()
	time.Sleep(5 * parentRetry)
	if n := checks.Load() - was; n != 0 {
		t.Fatalf("%d checks after the stop", n)
	}
}

// A header that a local error kept from being judged is judged again; one that
// was refused is fetched when it is named.
func TestHeaderCheckFailures(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		stay bool
	}{
		{"local error", fmt.Errorf("%w: read", consensus.ErrInternal), true},
		{"refusal", errors.New("refused"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newBoundNet(t)
			g := x.s.unnamed.Load()
			var fails atomic.Bool
			fails.Store(true)
			check := g.check
			g.check = func(h block.IHeader) error {
				if fails.Load() {
					return c.err
				}
				return check(h)
			}
			b := sibling(boundRoot, 0)
			x.view(10, b)
			x.serve(b)
			x.push(b)
			g.mu.Lock()
			waits := g.indexLocked(b.Hash()) >= 0
			g.mu.Unlock()
			if waits != c.stay || x.has(b) {
				t.Fatalf("waits %v, executed %v", waits, x.has(b))
			}
			fails.Store(false)
			if !c.stay {
				x.n.name(b)
			}
			x.wait("the block", func() bool { return x.has(b) })
			if fetched := len(x.asked) != 0; fetched == c.stay {
				t.Fatalf("fetched %v", fetched)
			}
		})
	}
}

// The usual case: the parent is named and being imported, the child came
// before its proposal. The child runs as soon as the parent is there; the timer
// is held so that only the import can start it.
func TestUnnamedChildOfNamedParentDoesNotWait(t *testing.T) {
	x := newBoundNet(t)
	g := x.s.unnamed.Load()
	g.mu.Lock()
	g.timer = true
	g.mu.Unlock()
	parent := sibling(boundRoot, 0)
	child := sibling(parent, 0)
	x.view(10, parent)
	x.view(11, child)
	x.n.name(parent)
	x.c.hold = make(chan struct{})
	go x.push(parent)
	x.wait("the parent at the lock", func() bool { x.c.mu.Lock(); defer x.c.mu.Unlock(); return x.c.standing == 1 })
	x.push(child)
	start := time.Now()
	close(x.c.hold)
	x.wait("the child", func() bool { return x.has(child) })
	if d := time.Since(start); d > parentRetry {
		t.Fatalf("the child started %v after its parent was let go", d)
	}
}

// The place of a view is kept while the view is near, also when its block
// failed in execution, and forgotten when it has passed.
func TestPlaceOfAView(t *testing.T) {
	x := newBoundNet(t)
	g := x.s.unnamed.Load()
	bs := family(3)
	x.view(10, bs...)
	run := g.run
	g.run = func(*block.Block) {} // fails: nothing is stored
	x.push(bs[0])
	g.run = run
	x.push(bs[1])
	if x.ran(bs) != 0 {
		t.Fatal("a failed execution gave the place back")
	}
	x.n.enter(11, 23)
	x.push(bs[2])
	settle()
	g.mu.Lock()
	places := len(g.places)
	g.mu.Unlock()
	if places != 0 || x.ran(bs) != 0 {
		t.Fatalf("%d places, %d executed", places, x.ran(bs))
	}
	// A body is kept for waitingBehind views, then only its hash.
	x.n.enter(10+waitingBehind, 40)
	settle()
	g.mu.Lock()
	kept := len(g.waiting)
	g.mu.Unlock()
	x.n.enter(11+waitingBehind, 40)
	settle()
	g.mu.Lock()
	defer g.mu.Unlock()
	if kept != 2 || len(g.waiting) != 0 || len(g.dropped) != 2 {
		t.Fatalf("%d kept, then %d and %d dropped", kept, len(g.waiting), len(g.dropped))
	}
}

// idle stores bs on the node without executing them.
func (x *boundNet) idle(bs ...*block.Block) {
	x.c.mu.Lock()
	defer x.c.mu.Unlock()
	for _, b := range bs {
		x.c.stored[b.Hash()], x.c.idle[b.Hash()] = b, true
	}
}

func (x *boundNet) applied(b *block.Block) bool { return x.c.HasAppliedBlock(b.Hash(), 0) }

func (x *boundNet) wantedParents() int {
	g := x.s.unnamed.Load()
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.wanted)
}

// The usual proposal: its parent is certified by the justify. Stored ancestors
// that are not applied are executed in the same pass, the oldest first, and
// nothing waits.
func TestStoredCertifiedAncestorsAreExecuted(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("block stored %v", stored), func(t *testing.T) {
			x := newBoundNet(t)
			bs := chainFrom(boundRoot, 4)
			for i, b := range bs {
				x.view(7+uint64(i), b)
			}
			x.idle(bs[:3]...)
			if stored {
				x.idle(bs[3])
			}
			x.serve(bs[3])
			x.n.quietly(bs[2], true) // the justify
			x.n.name(bs[3])
			x.s.FetchProposedBlock(bs[3].Hash(), 10)
			x.wait("the chain", func() bool { return x.applied(bs[3]) && x.checked(bs[3]) })
			if n := x.wantedParents(); n != 0 {
				t.Fatalf("%d parents waited", n)
			}
			x.c.mu.Lock()
			defer x.c.mu.Unlock()
			if !slices.Equal(x.c.order, []types.Hash{bs[0].Hash(), bs[1].Hash(), bs[2].Hash(), bs[3].Hash()}) {
				t.Fatal("not the oldest first")
			}
		})
	}
}

// A stored parent that is not applied is executed once it is certified, not
// for a proposal of its child.
func TestStoredParentWaitsForItsCertificate(t *testing.T) {
	x := newBoundNet(t)
	parent := sibling(boundRoot, 0)
	child := sibling(parent, 0)
	x.view(9, parent)
	x.view(10, child)
	x.idle(parent)
	x.serve(child)
	x.n.name(child)
	x.s.FetchProposedBlock(child.Hash(), 10)
	x.wait("the parent to be wanted", func() bool { return x.wantedParents() == 1 })
	settle()
	if x.applied(parent) || x.applied(child) {
		t.Fatal("executed for a proposal")
	}
	x.n.certify(parent)
	x.wait("both", func() bool { return x.applied(parent) && x.applied(child) })
}

// A wanted parent is forgotten after a time and can be asked for again.
func TestWantedParentExpires(t *testing.T) {
	x := newBoundNet(t)
	g := x.s.unnamed.Load()
	var passed atomic.Int64
	start := time.Now()
	g.now = func() time.Time { return start.Add(time.Duration(passed.Load())) }
	parent := sibling(boundRoot, 0)
	fetched := 0
	want := func() { g.wantParent(types.Hash{1}, parent.Hash(), func() { fetched++ }) }
	want()
	passed.Store(int64(wantedParentFor))
	g.wakeWanted()
	if x.wantedParents() != 1 {
		t.Fatal("forgotten too early")
	}
	passed.Add(1)
	g.wakeWanted()
	if x.wantedParents() != 0 {
		t.Fatal("kept too long")
	}
	want()
	x.n.quietly(parent, true)
	g.wakeWanted()
	if fetched != 1 {
		t.Fatalf("%d fetches", fetched)
	}
}

// What waits for a certificate holds hashes, not the body of the child.
func TestWantedParentHoldsNoBody(t *testing.T) {
	for name, take := range map[string]func(s *Service, b block.IBlock){
		"passive": func(s *Service, b block.IBlock) { s.importPassive(b, 50, 0) },
		"asked":   func(s *Service, b block.IBlock) { s.alignAndImport(b, 50) },
	} {
		t.Run(name, func(t *testing.T) {
			x := newBoundNet(t)
			body := func() weak.Pointer[block.Block] {
				b := sibling(sibling(boundRoot, 0), 0)
				x.view(10, b)
				x.n.quietly(b, false)
				take(x.s, b)
				x.c.mu.Lock()
				clear(x.c.future)
				x.c.mu.Unlock()
				return weak.Make(b)
			}()
			if x.wantedParents() != 1 {
				t.Fatal("setup: no parent is wanted")
			}
			x.wait("the body to be let go", func() bool { runtime.GC(); return body.Value() == nil })
			runtime.KeepAlive(x)
		})
	}
}

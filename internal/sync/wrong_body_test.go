// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// wrongBody is a copy of b with the same header, so with the same hash, and a
// body that the header does not commit to.
func wrongBody(t *testing.T, b *block.Block) *block.Block {
	t.Helper()
	c := block.NewBlock(b.Header(), nil).(*block.Block)
	c.Body().(*block.Body).Rewards = []*block.Reward{{Address: types.Address{1}, Amount: uint256.NewInt(1)}}
	if c.Hash() != b.Hash() {
		t.Fatal("the copy has another hash")
	}
	return c
}

// roads are the ways a single body comes in. Each asks anew for a hash that it
// asked for before.
var roads = map[string]func(x *boundNet, b *block.Block){
	"push":   func(x *boundNet, b *block.Block) { x.push(b) },
	"gossip": func(x *boundNet, b *block.Block) { x.gossip(b) },
	"fetch": func(x *boundNet, b *block.Block) {
		x.serve(b)
		x.s.fetchMissCache.Purge()
		x.s.fetchBlockByHash(b.Hash(), 10, nil)
	},
	"parent": func(x *boundNet, b *block.Block) {
		x.serve(b)
		x.s.passiveFetch.mu.Lock()
		x.s.passiveFetch.last = nil
		x.s.passiveFetch.mu.Unlock()
		x.s.fetchPassive(b.Hash(), 10, 0)
	},
}

// pushStream sends b as a leader does, over a stream of its own.
func (x *boundNet) pushStream(b *block.Block) {
	x.t.Helper()
	from, to := newFakeStreamPair(x.s.cfg.p2p.PeerID(), "leader")
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.s.blockPushStreamHandler(to)
	}()
	if err := WriteBlockChunk(from, x.c, b); err != nil {
		x.t.Fatal(err)
	}
	_ = from.Close()
	<-done
}

func (x *boundNet) wrongOnes() int {
	x.c.mu.Lock()
	defer x.c.mu.Unlock()
	return x.c.wrong
}

// A copy with a wrong body is dropped before anything is spent on it, and the
// true one is taken after it.
func TestWrongBodyKeepsNothingOut(t *testing.T) {
	for name, road := range roads {
		for _, named := range []bool{false, true} {
			how := name + " unnamed"
			if named {
				how = name + " named"
			}
			t.Run(how, func(t *testing.T) {
				x := newBoundNet(t)
				b := family(1)[0]
				x.view(10, b)
				if named {
					x.n.quietly(b, false)
				}
				road(x, wrongBody(t, b))
				settle()
				if n := x.wrongOnes(); n != 0 || x.has(b) {
					t.Fatalf("the wrong copy got to the chain %d times, stored %v", n, x.has(b))
				}
				road(x, b)
				x.wait("the true copy", func() bool { return x.has(b) })
				if x.s.hasBadBlock(b.Hash()) {
					t.Fatal("the hash was marked bad")
				}
			})
		}
	}
}

// The same while the block has to wait: the true copy waits, not the wrong one,
// and runs without a fetch when the block is named.
func TestWrongBodyDoesNotWait(t *testing.T) {
	for _, name := range []string{"push", "gossip"} {
		t.Run(name, func(t *testing.T) {
			x := newBoundNet(t)
			b := family(1)[0]
			x.view(40, b) // not a near view
			roads[name](x, wrongBody(t, b))
			roads[name](x, b)
			x.n.name(b)
			x.wait("the true copy", func() bool { return x.has(b) })
			if x.wrongOnes() != 0 || len(x.asked) != 0 {
				t.Fatalf("%d wrong copies used, %d fetches", x.wrongOnes(), len(x.asked))
			}
		})
	}
}

// A wrong copy that came first is asked for again once the block is named.
func TestWrongBodyIsFetchedWhenNamed(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	x.push(wrongBody(t, b))
	x.serve(b)
	x.n.name(b)
	x.wait("the fetched copy", func() bool { return x.has(b) })
}

// numberZero is a block of number 0 on the head, with a good seal.
func numberZero() *block.Block {
	h := block.CopyHeader(sibling(boundRoot, 7).Header().(*block.Header))
	h.Number = uint256.NewInt(0)
	return block.NewBlock(h, nil).(*block.Block)
}

// A block of number 0 is taken on no road: it is not executed, takes no place
// and is no half of a pair.
func TestNumberZeroIsRefused(t *testing.T) {
	for name, road := range roads {
		t.Run(name, func(t *testing.T) {
			x := newBoundNet(t)
			zero, b := numberZero(), family(1)[0]
			x.view(10, zero, b)
			road(x, zero)
			settle()
			if n := x.c.executed(); n != 0 || x.has(zero) {
				t.Fatalf("%d executions, stored %v", n, x.has(zero))
			}
			x.push(b)
			x.wait("the block of the view", func() bool { return x.has(b) })
			if p := x.s.SealedTwice(); len(p) != 0 {
				t.Fatalf("pairs %+v", p)
			}
		})
	}
	t.Run("range", func(t *testing.T) {
		x := newBoundNet(t)
		b := family(1)[0]
		got := x.s.filterBadBlocks(context.Background(), []block.IBlock{numberZero(), b})
		if len(got) != 1 || got[0].Hash() != b.Hash() {
			t.Fatalf("%d blocks left", len(got))
		}
	})
}

// A range with a wrong body in it stops there and leaves no mark: the same
// range from another peer goes in whole.
func TestWrongBodyInARangeLeavesNoMark(t *testing.T) {
	x := newBoundNet(t)
	a := family(1)[0]
	b := sibling(a, 1)
	ctx := context.Background()
	if _, n, err := x.s.insertCatchUpBlocks(ctx, []block.IBlock{a, wrongBody(t, b)}, false); err == nil || n != 1 {
		t.Fatalf("imported %d, err %v", n, err)
	}
	if x.has(b) || x.s.hasBadBlock(b.Hash()) {
		t.Fatalf("stored %v, marked bad %v", x.has(b), x.s.hasBadBlock(b.Hash()))
	}
	if _, _, err := x.s.insertCatchUpBlocks(ctx, []block.IBlock{a, b}, false); err != nil || !x.has(b) {
		t.Fatalf("the true range: stored %v, err %v", x.has(b), err)
	}
}

// A wrong copy of a named block does not take the place of the true one that
// waits.
func TestWrongBodyDoesNotReplaceTheWaitingOne(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(40, b) // not a near view
	x.push(b)
	x.n.quietly(b, false)
	x.push(wrongBody(t, b))
	x.wait("the waiting copy", func() bool { return x.has(b) })
	if x.wrongOnes() != 0 || len(x.asked) != 0 {
		t.Fatalf("%d wrong copies used, %d fetches", x.wrongOnes(), len(x.asked))
	}
}

// A wrong copy of a block that is stored and applied settles no verdict: the
// true copy after it is checked and passes.
func TestWrongBodySettlesNoVerdict(t *testing.T) {
	for name, road := range map[string]func(x *boundNet, b *block.Block){
		"gossip": func(x *boundNet, b *block.Block) { x.gossip(b) },
		"push":   func(x *boundNet, b *block.Block) { x.pushStream(b) },
	} {
		t.Run(name, func(t *testing.T) {
			x := newBoundNet(t)
			b := family(1)[0]
			x.view(10, b)
			x.n.name(b)
			x.c.mu.Lock()
			x.c.storeLocked(b)
			x.c.mu.Unlock()
			road(x, wrongBody(t, b))
			settle()
			if _, known := x.s.p1Verdicts.get(b.Hash()); known {
				t.Fatal("the wrong copy settled the verdict")
			}
			road(x, b)
			x.wait("the verdict of the true copy", func() bool {
				passed, known := x.s.p1Verdicts.get(b.Hash())
				return known && passed
			})
		})
	}
}

// Without a gate a copy that does not fit is dropped just the same.
func TestWrongBodyWithoutAGate(t *testing.T) {
	for _, name := range []string{"push", "gossip"} {
		x := newBoundNet(t)
		x.s.unnamed.Store(nil)
		b := family(1)[0]
		x.view(10, b)
		roads[name](x, wrongBody(t, b))
		if x.wrongOnes() != 0 {
			t.Errorf("%s: the wrong copy got to the chain", name)
		}
		roads[name](x, b)
		if !x.has(b) {
			t.Errorf("%s: the true copy was not taken", name)
		}
	}
}

// The notice of a block that ran from the queue settles a verdict only by a
// body that fits.
func TestWrongBodyFromTheQueueSettlesNoVerdict(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	x.c.mu.Lock()
	x.c.storeLocked(b)
	x.c.mu.Unlock()
	x.s.onFutureInserted(wrongBody(t, b))
	if _, known := x.s.p1Verdicts.get(b.Hash()); known {
		t.Fatal("the wrong copy settled the verdict")
	}
	x.s.onFutureInserted(b)
	if passed, known := x.s.p1Verdicts.get(b.Hash()); !known || !passed {
		t.Fatal("the true copy was not checked")
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// viewedChain is a fakeCommittedChain whose headers were sealed for view 10*height.
type viewedChain struct{ *fakeCommittedChain }

func (c viewedChain) HeaderView(h types.Hash) ViewNumber {
	num, _, ok := c.HeaderInfo(h)
	if !ok {
		return 0
	}
	return ViewNumber(10 * num)
}

// lateRig is a member whose marker is at height 40, the block of view 400, and what the
// halt was told. Its headers begin at from.
func lateRig(t *testing.T, from int) (r *waitingRig, halts *[]string) {
	r, halts = newWaitingRig(t), new([]string)
	if from > 2 {
		r.header(wcBlock(0xA0, from), uint64(from), wcBlock(0xA0, from-1))
		from++
	}
	r.grow(0xA0, wcBlock(0xA0, from-1), from, 41)
	r.chain.setHead(wcBlock(0xA0, 40))
	r.a.e.SetCommittedChain(viewedChain{r.chain})
	r.a.e.setForkHalt(func(evidence string) { *halts = append(*halts, evidence) })
	return r, halts
}

func (r *waitingRig) entry(h types.Hash) (c waitingCommit, ok bool) {
	r.a.e.mu.Lock()
	defer r.a.e.mu.Unlock()
	for _, c := range r.a.e.ch.waiting.list {
		if c.hash == h {
			return c, true
		}
	}
	return c, false
}

// A verified commit of an earlier view than the marker's commit holds no vote, and the
// headers of the own chain are compared with it although its own header is not here. The
// member's chain passes the height of the commit's view in each case.
func TestCommitOfAnEarlierViewThanTheMarkers(t *testing.T) {
	none, next, other := types.Hash{}, wcBlock(0xA0, 41), wcBlock(0xB0, 20)

	t.Run("on the chain", func(t *testing.T) {
		// Its header is missing here, its child names it.
		r, halts := lateRig(t, 2)
		h := wcBlock(0xA0, 20)
		r.chain.mu.Lock()
		delete(r.chain.headers, h)
		r.chain.mu.Unlock()
		r.commit(h, 200)
		r.want("it came", next, headAllow, 1, none)
		if got, ok := r.a.e.nextUnplacedCommit(); !ok || got != h {
			t.Fatalf("asked for %x, %v", got, ok)
		}
		r.a.e.compareLateCommits()
		r.want("compared", next, headAllow, 0, none)
		if len(*halts) != 0 {
			t.Fatalf("halted: %v", *halts)
		}
	})

	t.Run("not on the chain", func(t *testing.T) {
		for _, view := range []ViewNumber{200, 205, 399} { // of a block's view here and between two
			r, halts := lateRig(t, 2)
			r.commit(other, view)
			r.want("it came", next, headAllow, 1, none)
			r.a.e.compareLateCommits()
			r.want("compared", next, headWait, 1, other)
			if len(*halts) != 1 || !strings.Contains((*halts)[0], other.Hex()) || !strings.Contains((*halts)[0], wcBlock(0xA0, 40).Hex()) {
				t.Fatalf("halts %v", *halts)
			}
		}
	})

	t.Run("below the first header", func(t *testing.T) {
		r, halts := lateRig(t, 30)
		r.commit(other, 200)
		before := r.chain.headerReads()
		for range 3 {
			r.a.e.compareLateCommits()
			r.want("kept", next, headAllow, 1, none)
		}
		if c, ok := r.entry(other); !ok || !c.late || !c.looked {
			t.Fatalf("kept %v: %+v", ok, c)
		}
		if n := r.chain.headerReads() - before; n > 100 {
			t.Fatalf("%d header reads: the way is gone again in each round", n)
		}
		if got, ok := r.a.e.nextUnplacedCommit(); !ok || got != other {
			t.Fatalf("asked for %x, %v", got, ok)
		}
		if len(*halts) != 0 {
			t.Fatalf("halted: %v", *halts)
		}
		// The headers come: the pass goes on where it stopped.
		r.grow(0xA0, wcBlock(0xA0, 1), 2, 29)
		r.a.e.compareLateCommits()
		r.want("the headers came", next, headWait, 1, other)
		if len(*halts) != 1 {
			t.Fatalf("halts %v", *halts)
		}
	})

	t.Run("of a later view", func(t *testing.T) {
		r, halts := lateRig(t, 2)
		r.commit(other, 401)
		r.a.e.compareLateCommits()
		r.want("it holds the votes", next, headWait, 0, none)
		if len(*halts) != 0 {
			t.Fatalf("halted: %v", *halts)
		}
	})
}

// Commits of earlier views have a bound of their own: however many come, one that holds
// votes stays, and a commit that holds votes does not push them out either.
func TestCommitsOfEarlierViewsAreBounded(t *testing.T) {
	r, _ := lateRig(t, 30) // nothing below 30 can be compared
	holds := [2]types.Hash{{0xCC, 1}, {0xCC, 2}}
	r.commit(holds[0], 500)
	r.commit(holds[1], 510)
	h := func(i int) types.Hash { return types.Hash{0xE0, byte(i >> 8), byte(i)} }
	const n = maxWaitingCommits + 50
	for i := range n {
		r.commit(h(i), ViewNumber(1+i%250))
		if i == 10 {
			r.a.e.compareLateCommits()
		}
	}
	above, waiting, forked := r.state()
	if above != holds[1] || waiting != maxLateCommits+1 || forked != (types.Hash{}) {
		t.Fatalf("above %x, %d wait, forked %x", above, waiting, forked)
	}
	if c, ok := r.entry(holds[0]); !ok || c.late {
		t.Fatalf("the commit that holds votes: here %v, %+v", ok, c)
	}
	r.want("the votes are held", wcBlock(0xA0, 41), headWait, maxLateCommits+1, types.Hash{})
	asked := map[types.Hash]bool{}
	for range 4 {
		got, _ := r.a.e.nextUnplacedCommit()
		asked[got] = true
	}
	if !asked[holds[0]] || len(asked) != 3 {
		t.Fatalf("asked for %v", asked) // the one that holds votes every second time, two others between
	}
}

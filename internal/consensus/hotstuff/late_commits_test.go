// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"slices"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// viewedChain is a fakeCommittedChain whose headers carry the certificates in certs.
type viewedChain struct {
	*fakeCommittedChain
	certs map[types.Hash]*QuorumCertificate
}

func (c viewedChain) HeaderCommit(h types.Hash) *QuorumCertificate { return c.certs[h] }

// lateRig is a member whose marker is at height 40, committed in view 405, and what the
// halt was told. Its headers begin at from. The header at 13 carries the CommitQC of the
// block at 12, of view 122.
func lateRig(t *testing.T, from int) (r *waitingRig, halts *[]string) {
	r, halts = newWaitingRig(t), new([]string)
	if from > 2 {
		r.header(wcBlock(0xA0, from), uint64(from), wcBlock(0xA0, from-1))
		from++
	}
	r.grow(0xA0, wcBlock(0xA0, from-1), from, 41)
	r.chain.setHead(wcBlock(0xA0, 40))
	qc := p1CommitQC(t, r.a.setup, p1TestIdentity, 122, wcBlock(0xA0, 12))
	r.a.e.SetCommittedChain(viewedChain{r.chain, map[types.Hash]*QuorumCertificate{wcBlock(0xA0, 13): &qc}})
	r.a.e.mu.Lock()
	r.a.e.raisePersistedCommitted(&QuorumCertificate{View: 405, BlockHash: wcBlock(0xA0, 40)})
	r.a.e.mu.Unlock()
	r.a.e.setForkHalt(func(evidence string) { *halts = append(*halts, evidence) })
	return r, halts
}

// forgetMarker takes away the certificate of the marker.
func (r *waitingRig) forgetMarker() {
	r.a.e.mu.Lock()
	defer r.a.e.mu.Unlock()
	r.a.e.persistedCommitted = QuorumCertificate{}
	r.a.e.ch.cover = markerCover{}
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
// headers of the own chain are compared with it although its own header is not here. Only a
// chain that is whole down to a block committed in an earlier view shows two chains.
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
		for _, view := range []ViewNumber{200, 205, 401, 100} { // the last one is below the certificate at 12: down to genesis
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
		// Headers come, but not yet down to a block committed in an earlier view.
		r.header(wcBlock(0xA0, 13), 13, wcBlock(0xA0, 12))
		r.grow(0xA0, wcBlock(0xA0, 13), 14, 29)
		r.a.e.compareLateCommits()
		r.want("down to 13", next, headAllow, 1, none)
		// Then the rest: the pass goes on where it stopped.
		r.header(wcBlock(0xA0, 12), 12, wcBlock(0xA0, 11))
		r.a.e.compareLateCommits()
		r.want("the headers came", next, headWait, 1, other)
		if len(*halts) != 1 {
			t.Fatalf("halts %v", *halts)
		}
	})

	t.Run("of a later view", func(t *testing.T) {
		r, halts := lateRig(t, 2)
		r.commit(other, 406)
		r.a.e.compareLateCommits()
		r.want("it holds the votes", next, headWait, 0, none)
		if len(*halts) != 0 {
			t.Fatalf("halted: %v", *halts)
		}
	})
}

// A block proposed again is committed in a later view than its header names. It is found by
// its hash when its header comes late, also when the header of its child names a view below
// that commit. Without a certificate of the marker it holds the votes until then.
func TestLateCommitOfABlockProposedAgain(t *testing.T) {
	k, child, next := wcBlock(0xA0, 20), wcBlock(0xA0, 21), wcBlock(0xA0, 41)
	for _, view := range []ViewNumber{205, 215, 395} { // the headers of k and its child name 200 and 210
		for _, marker := range []bool{true, false} {
			r, halts := lateRig(t, 2)
			before, waits := headAllow, 1
			if !marker {
				r.forgetMarker()
				before, waits = headWait, 0 // it is the highest commit
			}
			r.dropHeader(k)
			r.commit(k, view)
			r.want("it came", next, before, waits, types.Hash{})
			r.a.e.compareLateCommits()
			r.want("met by its hash", next, headAllow, 0, types.Hash{})

			// The headers end just above it: nothing is shown.
			r.dropHeader(child)
			r.commit(k, view)
			r.a.e.compareLateCommits()
			r.want("the child is missing", next, before, waits, types.Hash{})
			r.header(child, 21, k)
			r.a.e.compareLateCommits()
			r.want("the child came", next, headAllow, 0, types.Hash{})
			if len(*halts) != 0 {
				t.Fatalf("view %d: halted: %v", view, *halts)
			}
		}
	}
}

// The marker's block was proposed again: its header names view 400, its commit is of 405. A commit of view 402 without a
// header, and a later certificate whose headers lead down to the marker without it, are no
// fork as long as the marker's certificate is not at hand: the commit may be below the marker.
func TestCommitOfAViewBetweenHeaderAndCertificate(t *testing.T) {
	k, x := types.Hash{0xCC}, wcBlock(0xA0, 43)
	r, halts := lateRig(t, 2)
	r.forgetMarker()
	r.commit(k, 402)
	r.commit(x, 450)
	r.grow(0xA0, wcBlock(0xA0, 41), 42, 43)
	r.want("no certificate of the marker", wcBlock(0xA0, 44), headWait, 1, types.Hash{})
	r.a.e.mu.Lock()
	r.a.e.raisePersistedCommitted(&QuorumCertificate{View: 405, BlockHash: wcBlock(0xA0, 40)})
	r.a.e.mu.Unlock()
	r.header(wcBlock(0xA0, 44), 44, x)
	r.want("passed by the marker", wcBlock(0xA0, 44), headAllow, 1, types.Hash{})
	if len(*halts) != 0 {
		t.Fatalf("halted: %v", *halts)
	}
	r.a.e.compareLateCommits() // whole down to 12, committed in view 122: now it is one
	r.want("compared", wcBlock(0xA0, 44), headWait, 1, k)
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

// The view of the marker is not known and the way down to the commit that holds the votes ends
// at a missing header, while another walk waits at a gap of its own. The header is asked for in
// each round, its link is taken, and the way goes on.
func TestHeaderOfTheLateWayIsAskedForBesideAnotherGap(t *testing.T) {
	r, _ := lateRig(t, 2)
	r.forgetMarker()
	hdr := ffHeader(t, 19, wcBlock(0xA0, 18), 190, nil)
	gap, k, next, other := hdr.Hash(), wcBlock(0xA0, 18), wcBlock(0xA0, 41), types.Hash{0xDD}
	r.header(wcBlock(0xA0, 20), 20, gap)
	r.dropHeader(k)
	e := r.a.e
	r.commit(k, 200)
	e.compareLateCommits()
	for range 3 {
		e.mu.Lock()
		e.ch.gap, e.ch.gapNum = other, 7
		e.mu.Unlock()
		if need := r.needs(); !slices.Contains(need, gap) || !slices.Contains(need, other) {
			t.Fatalf("asked for %x", need)
		}
		e.compareLateCommits()
	}
	if v := chVerdict(e, next); v != headWait {
		t.Fatalf("verdict %v", v)
	}
	e.takeHeaderLink(hdr)
	e.compareLateCommits()
	r.want("the link came", next, headAllow, 0, types.Hash{})
}

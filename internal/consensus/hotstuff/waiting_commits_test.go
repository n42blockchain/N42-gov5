package hotstuff

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// waitingRig is a member at the head of a chain of numbered blocks, with the
// marker at height 1.
type waitingRig struct {
	t     *testing.T
	a     *aaEnv
	chain *fakeCommittedChain
}

func wcBlock(branch byte, height int) types.Hash {
	return types.Hash{branch, byte(height >> 8), byte(height), 1}
}

func newWaitingRig(t *testing.T) *waitingRig {
	r := &waitingRig{t, aaNew(t, 0, 5000, 1), newFakeCommittedChain(p1TestIdentity.GenesisHash)}
	r.grow(0xA0, p1TestIdentity.GenesisHash, 1, 1)
	r.chain.commit(wcBlock(0xA0, 1))
	r.a.e.SetCommittedChain(r.chain)
	return r
}

func (r *waitingRig) grow(branch byte, parent types.Hash, from, to int) {
	for i := from; i <= to; i++ {
		r.header(wcBlock(branch, i), uint64(i), parent)
		parent = wcBlock(branch, i)
	}
}

func (r *waitingRig) header(h types.Hash, num uint64, parent types.Hash) {
	r.chain.mu.Lock()
	defer r.chain.mu.Unlock()
	r.chain.headers[h] = fcHeader{num: num, parent: parent}
}

func (r *waitingRig) commit(h types.Hash, view ViewNumber) {
	r.a.e.mu.Lock()
	defer r.a.e.mu.Unlock()
	r.a.e.noteCommitted(&QuorumCertificate{View: view, BlockHash: h})
}

func (r *waitingRig) state() (above types.Hash, waiting int, forked types.Hash) {
	r.a.e.mu.Lock()
	defer r.a.e.mu.Unlock()
	return r.a.e.ch.aboveMarker, len(r.a.e.ch.waiting.list), r.a.e.ch.forked
}

func (r *waitingRig) want(what string, block types.Hash, v headVerdict, waiting int, forked types.Hash) {
	r.t.Helper()
	got := chVerdict(r.a.e, block)
	if _, n, f := r.state(); got != v || n != waiting || f != forked {
		r.t.Fatalf("%s: verdict %v, %d wait, forked %x; want %v, %d, %x", what, got, n, f, v, waiting, forked)
	}
}

// X at 200 and Y at 210 are committed and neither is linked. When Y's chain
// comes, X is looked for on it: found, it is forgotten; another block there is an
// alarm and no block gets a vote.
func TestTwoWaitingCommits(t *testing.T) {
	none := types.Hash{}
	for _, xHeader := range []bool{true, false} {
		for _, onChain := range []bool{true, false} {
			t.Run(fmt.Sprintf("X's header first=%v/on Y's chain=%v", xHeader, onChain), func(t *testing.T) {
				r := newWaitingRig(t)
				x, y := wcBlock(0xA0, 200), wcBlock(0xA0, 210)
				if !onChain {
					x = wcBlock(0xB0, 200)
				}
				if xHeader {
					r.header(x, 200, wcBlock(0xA0, 199))
				}
				for view, h := range []types.Hash{x, y} {
					if err := am38Deliver(t, r.a.e, r.a.timeout(5000+ViewNumber(view), 1+view, p1CommitQC(t, r.a.setup, p1TestIdentity, 200+ViewNumber(view), h))); err != nil {
						t.Fatal(err)
					}
				}
				if above, n, _ := r.state(); above != y || n != 1 {
					t.Fatalf("above the marker %x, %d wait", above, n)
				}
				child := wcBlock(0xA0, 211)
				r.want("nothing linked", wcBlock(0xB0, 2), headWait, 1, none)
				r.header(y, 210, wcBlock(0xA0, 209))
				r.header(child, 211, y)
				r.want("Y's header is here", child, headAllow, 1, none)
				r.grow(0xA0, wcBlock(0xA0, 1), 2, 209)
				if onChain {
					r.want("X is on Y's chain", child, headAllow, 0, none)
					r.chain.commit(child)
					r.want("the marker is above both", child, headAllow, 0, none)
					return
				}
				if !xHeader {
					r.want("X has no height", child, headAllow, 1, none)
					r.header(x, 200, wcBlock(0xA0, 199))
				}
				for _, b := range []types.Hash{child, y, x} {
					r.want("X is beside Y's chain", b, headWait, 1, x)
				}
			})
		}
	}
}

// The canonical chain answers for the commits at or below the marker.
func TestWaitingCommitBelowTheMarker(t *testing.T) {
	for _, onChain := range []bool{true, false} {
		r := newWaitingRig(t)
		r.grow(0xA0, wcBlock(0xA0, 1), 2, 30)
		x := wcBlock(0xA0, 10)
		if !onChain {
			x = wcBlock(0xB0, 10)
			r.header(x, 10, wcBlock(0xA0, 9))
		}
		r.commit(x, 40)
		r.commit(types.Hash{0xEE}, 90) // no header of it
		r.chain.commit(wcBlock(0xA0, 20))
		if onChain {
			r.want("canonical", wcBlock(0xA0, 21), headWait, 0, types.Hash{})
		} else {
			r.want("not canonical", wcBlock(0xA0, 21), headWait, 1, x)
		}
	}
}

// Any order of commits and headers of one chain ends with nothing waiting and no
// alarm, and no check reads the same headers again and again.
func TestWaitingCommitsOfOneChainEndEmpty(t *testing.T) {
	const height = 300
	for seed := range int64(40) {
		rnd := rand.New(rand.NewSource(seed))
		r := newWaitingRig(t)
		todo := make([]func(), 0, 2*height)
		for i := 2; i <= height; i++ {
			todo = append(todo, func() { r.header(wcBlock(0xA0, i), uint64(i), wcBlock(0xA0, i-1)) })
			if rnd.Intn(4) == 0 {
				todo = append(todo, func() { r.commit(wcBlock(0xA0, i), ViewNumber(10*i)) })
			}
		}
		todo = append(todo, func() { r.commit(wcBlock(0xA0, height), 10*height) })
		rnd.Shuffle(len(todo), func(i, j int) { todo[i], todo[j] = todo[j], todo[i] })
		for _, do := range todo {
			do()
			chVerdict(r.a.e, types.Hash{0xEE})
			if _, _, forked := r.state(); forked != (types.Hash{}) {
				t.Fatalf("seed %d: alarm on %x of the one chain", seed, forked)
			}
		}
		for range height/waitingCommitsPerCheck + 2 {
			chVerdict(r.a.e, types.Hash{0xEE})
		}
		r.want("all linked", wcBlock(0xA0, height), headAllow, 0, types.Hash{})
	}
}

// One check reads a bounded number of headers, however many commits wait, and
// what was followed once isn't read again.
func TestWaitingCommitsCost(t *testing.T) {
	r := newWaitingRig(t)
	for i := range 500 {
		r.commit(types.Hash{0xE0, byte(i >> 8), byte(i)}, ViewNumber(100+i))
	}
	r.header(wcBlock(0xA0, 1000), 1000, wcBlock(0xA0, 999))
	r.grow(0xA0, wcBlock(0xA0, 100), 101, 999)
	r.commit(wcBlock(0xA0, 1000), 5000)
	child := wcBlock(0xA0, 1001)
	r.header(child, 1001, wcBlock(0xA0, 1000))
	chVerdict(r.a.e, child)
	before := r.chain.headerReads()
	chVerdict(r.a.e, child)
	if n := r.chain.headerReads() - before; n > waitingCommitsPerCheck+8 {
		t.Fatalf("%d header reads in one check", n)
	}
	r.commit(child, 5010) // its walk goes on where the last one stopped
	before = r.chain.headerReads()
	chVerdict(r.a.e, child)
	if n := r.chain.headerReads() - before; n > waitingCommitsPerCheck+8 {
		t.Fatalf("%d header reads after the next commit", n)
	}
}

// Past the bound an entry in the middle goes, never the lowest or the highest.
func TestWaitingCommitsAreBounded(t *testing.T) {
	r := newWaitingRig(t)
	h := func(i int) types.Hash { return types.Hash{0xE0, byte(i >> 8), byte(i)} }
	const n = maxWaitingCommits + 50
	for i := range n {
		r.commit(h(i), ViewNumber(100+i))
	}
	above, waiting, forked := r.state()
	w := &r.a.e.ch.waiting
	if above != h(n-1) || waiting != maxWaitingCommits || len(w.index) != waiting || !w.full || forked != (types.Hash{}) {
		t.Fatalf("above %x, %d wait, index %d, full %v", above, waiting, len(w.index), w.full)
	}
	if w.list[0].hash != h(0) || w.list[waiting-1].hash != h(n-2) {
		t.Fatal("the lowest or the highest was given up")
	}
}

// A CommitQC that comes after a higher one waits like the others.
func TestLateCommitWaitsToo(t *testing.T) {
	r := newWaitingRig(t)
	x, y := wcBlock(0xB0, 200), wcBlock(0xA0, 210)
	for i, h := range []types.Hash{y, x} {
		q := p1CommitQC(t, r.a.setup, p1TestIdentity, 201-ViewNumber(i), h)
		r.a.e.mu.Lock()
		r.a.e.commitByQC(&q, "test")
		r.a.e.mu.Unlock()
	}
	if above, n, _ := r.state(); above != y || n != 1 {
		t.Fatalf("above the marker %x, %d wait", above, n)
	}
	r.header(x, 200, wcBlock(0xA0, 199))
	r.header(y, 210, wcBlock(0xA0, 209))
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 209)
	r.want("X is beside Y's chain", y, headWait, 1, x)
}

// joinedRig is waitingRig after a snapshot join: rows from 1000, the marker at 1001.
func joinedRig(t *testing.T) *waitingRig {
	r := newWaitingRig(t)
	r.header(wcBlock(0xA0, 1000), 1000, wcBlock(0xA0, 999))
	r.grow(0xA0, wcBlock(0xA0, 1000), 1001, 1003)
	r.chain.mu.Lock()
	r.chain.canonical = map[uint64]types.Hash{1000: wcBlock(0xA0, 1000), 1001: wcBlock(0xA0, 1001)}
	r.chain.head, r.chain.atGenesis = wcBlock(0xA0, 1001), false
	r.chain.mu.Unlock()
	return r
}

// An old commit below the first canonical row can never be linked. It waits on the
// list and holds no vote, before the member's first commit and after it.
func TestOldCommitAtAJoinedMember(t *testing.T) {
	none, old := types.Hash{}, types.Hash{0xCC}
	r := joinedRig(t)
	r.header(old, 500, types.Hash{0xCD})
	r.commit(old, 700)
	r.want("no commit yet", wcBlock(0xA0, 1002), headAllow, 1, none)
	r.want("a fork of the marker", wcBlock(0xB0, 1002), headWait, 1, none)

	// Without its header, before the member's first commit, it is the highest one and
	// the next block waits until the lock moves or the next commit comes.
	for _, lockMoves := range []bool{true, false} {
		r := joinedRig(t)
		r.commit(old, 700)
		for range 2 {
			r.want("no commit yet, header missing", wcBlock(0xA0, 1002), headWait, 0, none)
		}
		if lockMoves {
			r.a.e.mu.Lock()
			r.a.e.roundState.UpdateLockedQC(&QuorumCertificate{View: 1500, BlockHash: wcBlock(0xA0, 1001)})
			r.a.e.mu.Unlock()
			r.want("the lock moved", wcBlock(0xA0, 1002), headAllow, 0, none)
			continue
		}
		r.commit(wcBlock(0xA0, 1002), 1510)
		r.want("the next commit", wcBlock(0xA0, 1003), headAllow, 1, none)
	}

	for _, stored := range []bool{true, false} {
		r := joinedRig(t)
		r.commit(wcBlock(0xA0, 1001), 1500)
		r.want("the marker is the last commit", wcBlock(0xA0, 1002), headAllow, 0, none)
		if stored {
			r.header(old, 500, types.Hash{0xCD})
		}
		for range 2 {
			r.commit(old, 700)
			r.want("the old one came", wcBlock(0xA0, 1002), headAllow, 1, none)
		}
		r.commit(wcBlock(0xA0, 1002), 1510)
		r.want("the next commit", wcBlock(0xA0, 1003), headAllow, 1, none)
	}
}

// The chain of the highest commit must meet the canonical one at the marker, also
// when no other commit waits.
func TestCommitBesideTheMarker(t *testing.T) {
	for _, markerAt := range []int{5, 7} { // the walk stops at the marker, or the marker passes it
		r := newWaitingRig(t)
		r.grow(0xA0, wcBlock(0xA0, 1), 2, 8)
		r.chain.commit(wcBlock(0xA0, 5))
		x := wcBlock(0xB0, 20)
		r.header(x, 20, wcBlock(0xB0, 19))
		r.commit(x, 200)
		child := wcBlock(0xB0, 21)
		r.header(child, 21, x)
		r.want("not linked", child, headAllow, 0, types.Hash{})
		if markerAt > 5 {
			r.grow(0xB0, wcBlock(0xB0, 6), 7, 19)
			r.want("followed down to 7", child, headAllow, 0, types.Hash{})
			r.chain.commit(wcBlock(0xA0, markerAt))
		}
		r.grow(0xB0, wcBlock(0xA0, 4), 5, 19)
		for _, b := range []types.Hash{child, wcBlock(0xA0, 8)} {
			r.want("beside the marker", b, headWait, 0, x)
		}
	}
}

// A commit without a header is found above the marker after the marker took the
// highest one: the votes are held against it at once.
func TestWaitingCommitAboveTheMarker(t *testing.T) {
	r := newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 6)
	x := wcBlock(0xB0, 9)
	r.commit(x, 40)
	r.commit(wcBlock(0xA0, 5), 50)
	r.chain.commit(wcBlock(0xA0, 5))
	next := wcBlock(0xA0, 6)
	r.want("x has no header", next, headAllow, 1, types.Hash{})
	r.header(x, 9, wcBlock(0xB0, 8))
	for range 2 {
		if v := chVerdict(r.a.e, next); v == headAllow {
			t.Fatal("a block that does not extend a verified commit above the marker gets a vote")
		}
	}
	r.grow(0xB0, wcBlock(0xB0, 4), 5, 8)
	r.want("linked beside the marker", next, headWait, 0, x)
}

// Entries without a header do not keep the others from being compared.
func TestEntriesWithoutAHeaderDoNotBlockTheOthers(t *testing.T) {
	r := newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 30)
	for i := range 3 * waitingCommitsPerCheck {
		r.commit(types.Hash{0xE0, byte(i)}, ViewNumber(10+i))
	}
	x := wcBlock(0xB0, 10)
	r.header(x, 10, wcBlock(0xB0, 9))
	r.commit(x, 500)
	r.commit(wcBlock(0xA0, 20), 600)
	r.chain.commit(wcBlock(0xA0, 20))
	for range 5 {
		chVerdict(r.a.e, wcBlock(0xA0, 21))
	}
	if _, _, forked := r.state(); forked != x {
		t.Fatalf("forked %x, want %x", forked, x)
	}
}

// The lock's block may be the marker itself: a block on it is allowed while the
// header of the highest commit is missing.
func TestLockOnTheMarkerWhileACommitHasNoHeader(t *testing.T) {
	r := newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 6)
	r.chain.commit(wcBlock(0xA0, 5))
	r.a.e.mu.Lock()
	r.a.e.roundState.lockedQC = QuorumCertificate{View: 50, BlockHash: wcBlock(0xA0, 5)}
	r.a.e.mu.Unlock()
	r.commit(types.Hash{0xEE}, 90)
	r.want("on the lock", wcBlock(0xA0, 6), headAllow, 0, types.Hash{})
	r.want("beside it", wcBlock(0xB0, 6), headWait, 0, types.Hash{})
}

// Off profile 1 an unknown link of the restart's commit below the marker holds no
// vote, as before.
func TestUnknownLinkOffProfile1(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	r := joinedRig(t)
	old := types.Hash{0xCC}
	r.header(old, 500, types.Hash{0xCD})
	e.SetCommittedChain(r.chain)
	e.mu.Lock()
	e.noteRestartCommitted(&QuorumCertificate{View: 700, BlockHash: old})
	e.mu.Unlock()
	if v := chVerdict(e, wcBlock(0xA0, 1002)); v != headAllow || len(e.ch.waiting.list) != 0 {
		t.Fatalf("verdict %v, %d on the list", v, len(e.ch.waiting.list))
	}
}

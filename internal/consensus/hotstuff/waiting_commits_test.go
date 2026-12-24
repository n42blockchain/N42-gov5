package hotstuff

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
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

// commitOnly notes a commit and leaves the comparison to the checks that follow.
func (r *waitingRig) commitOnly(h types.Hash, view ViewNumber) {
	r.a.e.mu.Lock()
	defer r.a.e.mu.Unlock()
	r.a.e.noteSource(&QuorumCertificate{View: view, BlockHash: h})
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
				r.want("Y's header is here", child, headWait, 1, none)
				r.grow(0xA0, wcBlock(0xA0, 1), 2, 209)
				if onChain {
					r.want("X is on Y's chain", child, headAllow, 0, none)
					r.chain.commit(child)
					r.want("the marker is above both", child, headAllow, 0, none)
					return
				}
				if !xHeader {
					r.want("X has no height, Y covers the marker", child, headAllow, 1, none)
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
	if n := r.chain.headerReads() - before; n > waitingCommitsPerCheck+maxLaterMissing+8 {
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
// list and holds no vote, unless its header is missing and nothing says that the marker was
// past it when it came.
func TestOldCommitAtAJoinedMember(t *testing.T) {
	none, old := types.Hash{}, types.Hash{0xCC}
	r := joinedRig(t)
	r.header(old, 500, types.Hash{0xCD})
	r.commit(old, 700)
	r.want("no commit yet", wcBlock(0xA0, 1002), headAllow, 1, none)
	r.want("a fork of the marker", wcBlock(0xB0, 1002), headWait, 1, none)

	// Without its header, before the member's first commit, it is the highest one and
	// the next block waits until that header comes. A higher lock or commit does not
	// show where the old one stands.
	for _, headerComes := range []bool{true, false} {
		r := joinedRig(t)
		r.commit(old, 700)
		for range 2 {
			r.want("no commit yet, header missing", wcBlock(0xA0, 1002), headWait, 0, none)
		}
		if headerComes {
			r.a.e.mu.Lock()
			r.a.e.roundState.UpdateLockedQC(&QuorumCertificate{View: 1500, BlockHash: wcBlock(0xA0, 1001)})
			r.a.e.mu.Unlock()
			r.want("the lock moved", wcBlock(0xA0, 1002), headWait, 0, none)
			r.wantNeed(old)
			r.header(old, 500, types.Hash{0xCD})
			r.want("the header came", wcBlock(0xA0, 1002), headAllow, 1, none)
			continue
		}
		r.commit(wcBlock(0xA0, 1002), 1510)
		r.want("the next commit covers the marker", wcBlock(0xA0, 1003), headAllow, 1, none)
		r.header(old, 500, types.Hash{0xCD})
		r.want("the next commit, the header came", wcBlock(0xA0, 1003), headAllow, 1, none)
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
		r.want("not linked", child, headWait, 0, types.Hash{})
		if markerAt > 5 {
			r.grow(0xB0, wcBlock(0xB0, 6), 7, 19)
			r.want("followed down to 7", child, headWait, 0, types.Hash{})
			r.chain.commit(wcBlock(0xA0, markerAt))
		}
		r.grow(0xB0, wcBlock(0xA0, 4), 5, 19)
		for _, b := range []types.Hash{child, wcBlock(0xA0, 8)} {
			r.want("beside the marker", b, headWait, 0, x)
		}
	}
}

// A commit of an earlier view than the marker's is found above the marker when its header
// comes: the votes are held against it at once.
func TestWaitingCommitAboveTheMarker(t *testing.T) {
	r := newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 6)
	x := wcBlock(0xB0, 9)
	r.commit(x, 40)
	r.commit(wcBlock(0xA0, 5), 50)
	r.chain.commit(wcBlock(0xA0, 5))
	next := wcBlock(0xA0, 6)
	r.want("x has no header, the marker's commit is a later one", next, headAllow, 1, types.Hash{})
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

// While the header of the highest commit is missing a block on the lock waits, here on the
// marker itself, as one beside it does.
func TestLockOnTheMarkerWhileACommitHasNoHeader(t *testing.T) {
	r := newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 6)
	r.chain.commit(wcBlock(0xA0, 5))
	r.a.e.mu.Lock()
	r.a.e.roundState.lockedQC = QuorumCertificate{View: 50, BlockHash: wcBlock(0xA0, 5)}
	r.a.e.mu.Unlock()
	r.commit(types.Hash{0xEE}, 90)
	r.want("on the lock", wcBlock(0xA0, 6), headWait, 0, types.Hash{})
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

// staleRows is a member with the marker at height 6 of the committed chain, where
// the rows at 3 and 4 name a chain beside it. The headers of both chains are here.
func staleRows(t *testing.T) *waitingRig {
	r := newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 8)
	r.grow(0xB0, wcBlock(0xA0, 2), 3, 4)
	r.chain.commit(wcBlock(0xA0, 6))
	r.chain.mu.Lock()
	r.chain.canonical[3], r.chain.canonical[4] = wcBlock(0xB0, 3), wcBlock(0xB0, 4)
	r.chain.mu.Unlock()
	return r
}

// wantNeed checks the blocks whose headers are asked for.
func (r *waitingRig) wantNeed(want ...types.Hash) {
	r.t.Helper()
	if waits, need, _ := r.a.e.WaitsForCommit(); waits || !slices.Equal(need, want) {
		r.t.Fatalf("waits %v, needs %x, want %x", waits, need, want)
	}
}

func (r *waitingRig) dropHeader(h types.Hash) {
	r.chain.mu.Lock()
	defer r.chain.mu.Unlock()
	delete(r.chain.headers, h)
}

// Below the marker the marker's headers say what is committed, whatever the rows
// name. Where a header is missing, a row counts only for the block it names.
func TestMarkerHeadersBeforeRows(t *testing.T) {
	committed, beside, next := wcBlock(0xA0, 4), wcBlock(0xB0, 4), wcBlock(0xA0, 7)
	for _, highest := range []bool{false, true} { // on the list, or as the highest commit
		for _, gap := range []bool{false, true} {
			for _, late := range []types.Hash{committed, beside} {
				t.Run(fmt.Sprintf("highest=%v/header missing=%v/%x", highest, gap, late[0]), func(t *testing.T) {
					r := staleRows(t)
					if gap {
						r.dropHeader(wcBlock(0xA0, 5))
					}
					if !highest {
						r.commit(wcBlock(0xA0, 6), 60)
						r.want("before", next, headAllow, 0, types.Hash{})
					}
					r.commit(late, 40)
					switch {
					case gap && late == committed:
						// The row names another block and shows nothing: no alarm, the
						// commit waits for the header, which is fetched.
						r.want("the header is missing", next, headAllow, 1, types.Hash{})
						r.wantNeed(wcBlock(0xA0, 5))
						r.header(wcBlock(0xA0, 5), 5, wcBlock(0xA0, 4))
						r.want("the header came", next, headAllow, 0, types.Hash{})
						r.wantNeed()
					case gap || late == committed: // the row names it, or the headers do
						r.want("on the marker's chain", next, headAllow, 0, types.Hash{})
						r.wantNeed()
					case highest:
						r.want("beside the marker's chain", next, headWait, 0, late)
					default:
						r.want("beside the marker's chain", next, headWait, 1, late)
					}
				})
			}
		}
	}
}

// The chain of the highest commit meets the marker's below the marker: the headers
// answer there too.
func TestHighestCommitMeetsBelowTheMarker(t *testing.T) {
	for _, onChain := range []bool{true, false} {
		r := staleRows(t)
		r.chain.mu.Lock()
		r.chain.head = wcBlock(0xA0, 3)
		r.chain.mu.Unlock()
		x, branch := wcBlock(0xA0, 8), byte(0xA0)
		if !onChain {
			x, branch = wcBlock(0xB0, 8), 0xB0
			r.grow(0xB0, wcBlock(0xB0, 4), 5, 8)
		}
		r.dropHeader(wcBlock(branch, 4))
		r.commit(x, 80)
		child := wcBlock(branch, 9)
		r.header(child, 9, x)
		r.want("followed down to 4", child, headWait, 0, types.Hash{})
		r.header(wcBlock(0xA0, 4), 4, wcBlock(0xA0, 3))
		r.header(wcBlock(0xB0, 4), 4, wcBlock(0xB0, 3))
		r.chain.mu.Lock()
		r.chain.head = wcBlock(0xA0, 6)
		r.chain.mu.Unlock()
		if onChain {
			r.want("on it", child, headAllow, 0, types.Hash{})
		} else {
			r.want("beside it", child, headWait, 0, x)
		}
	}
}

// The vote rule reads the same way for a block below the marker, on profile 1.
func TestVoteBelowTheMarker(t *testing.T) {
	r := staleRows(t)
	r.want("the committed block", wcBlock(0xA0, 4), headAllow, 0, types.Hash{})
	r.want("the block beside it", wcBlock(0xB0, 4), headRefuse, 0, types.Hash{})
	r.dropHeader(wcBlock(0xA0, 5))
	r.want("a header is missing, the row differs", wcBlock(0xA0, 4), headWait, 0, types.Hash{})
	r.wantNeed(wcBlock(0xA0, 5))
	r.want("a header is missing, the row names it", wcBlock(0xB0, 4), headAllow, 0, types.Hash{})

	// Above the marker a row that differs shows nothing.
	r = staleRows(t)
	r.dropHeader(wcBlock(0xA0, 5))
	r.chain.mu.Lock()
	r.chain.head = wcBlock(0xA0, 2)
	r.chain.mu.Unlock()
	r.commit(wcBlock(0xA0, 6), 60)
	r.want("below a commit above the marker", wcBlock(0xA0, 4), headWait, 0, types.Hash{})

	e, _ := newTestEngine(t, newTestSetup(t, 4), 0)
	e.SetCommittedChain(staleRows(t).chain)
	if a, b := chVerdict(e, wcBlock(0xA0, 4)), chVerdict(e, wcBlock(0xB0, 4)); a != headRefuse || b != headAllow {
		t.Fatalf("off profile 1 the row answers: %v, %v", a, b)
	}
}

// The commits lie far below the marker. A check reads a bounded number of headers,
// an unfinished pass is neither the alarm nor forgets a commit, the marker moves on
// meanwhile, and no header is read again and again.
func TestCommitsFarBelowTheMarker(t *testing.T) {
	const top = 3*chMaxWalk + 100
	for _, onChain := range []bool{true, false} {
		r := newWaitingRig(t)
		r.grow(0xA0, wcBlock(0xA0, 1), 2, top+40)
		r.chain.commit(wcBlock(0xA0, top))
		r.commit(wcBlock(0xA0, top), 9000)
		r.want("before", wcBlock(0xA0, top+1), headAllow, 0, types.Hash{})
		low := wcBlock(0xA0, 5)
		if !onChain {
			low = wcBlock(0xB0, 5)
			r.header(low, 5, wcBlock(0xA0, 4))
		}
		r.commitOnly(low, 50)
		for i := range 20 {
			r.commitOnly(wcBlock(0xA0, 10+i), ViewNumber(100+i))
		}
		r.chain.mu.Lock()
		for i := range 100 { // rows of another chain
			r.chain.canonical[uint64(2+i)] = wcBlock(0xCC, 2+i)
		}
		r.chain.mu.Unlock()
		start, checks := r.chain.headerReads(), 0
		for at := top; ; at++ {
			before := r.chain.headerReads()
			v := chVerdict(r.a.e, wcBlock(0xA0, at+1))
			checks++
			if n := r.chain.headerReads() - before; n > chMaxWalk+laterSteps+3*waitingCommitsPerCheck {
				// 1280 below the marker, 256 for the later certificates, 16 looks for a header, and
				// up to 32 for the sides of the 21 commits and the block that is asked about
				t.Fatalf("check %d read %d headers", checks, n)
			}
			_, waiting, forked := r.state()
			if !onChain && checks > 1 && forked == low {
				break // the later commits just above it show it before the pass is there
			}
			want := headAllow
			if checks == 1 { // the headers of 16 of the 21 commits are looked for, the others hold the votes
				want = headWait
			}
			if checks < 4 && (v != want || waiting != 21 || forked != (types.Hash{})) {
				t.Fatalf("check %d: %v, %d wait, forked %x", checks, v, waiting, forked)
			}
			if onChain && waiting == 0 && forked == (types.Hash{}) {
				break
			}
			if checks == 6 {
				t.Fatalf("%d wait, forked %x", waiting, forked)
			}
			r.chain.mu.Lock()
			r.chain.head = wcBlock(0xA0, at+1)
			r.chain.mu.Unlock()
		}
		if n := r.chain.headerReads() - start; n > top+laterSteps+200 {
			t.Fatalf("%d headers read for %d blocks", n, top)
		}
	}
}

// A commit that comes above the place reached is compared too. With a commit that
// cannot be linked on the list, the checks that follow read next to nothing.
func TestCommitAboveThePlaceReached(t *testing.T) {
	r := joinedRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1000), 1001, 1300)
	r.chain.mu.Lock()
	r.chain.head = wcBlock(0xA0, 1299)
	r.chain.mu.Unlock()
	next, old, x := wcBlock(0xA0, 1300), types.Hash{0xCC}, wcBlock(0xB0, 1100)
	r.commit(wcBlock(0xA0, 1299), 9000)
	r.header(old, 500, types.Hash{0xCD})
	r.commit(old, 50)
	r.want("not linked", next, headAllow, 1, types.Hash{})
	r.commit(wcBlock(0xA0, 1100), 300)
	r.want("on the chain", next, headAllow, 1, types.Hash{})
	before := r.chain.headerReads()
	r.want("again", next, headAllow, 1, types.Hash{})
	if n := r.chain.headerReads() - before; n > 8 {
		t.Fatalf("%d headers read", n)
	}
	r.header(x, 1100, wcBlock(0xA0, 1099))
	r.commit(x, 310)
	r.want("beside it", next, headWait, 2, x)
}

// The place reached belongs to the marker it began with: when the marker is taken
// back and another chain is committed, the pass begins again.
func TestMarkerOnAnotherChain(t *testing.T) {
	const top = chMaxWalk + 100
	r := newWaitingRig(t)
	r.grow(0xB0, wcBlock(0xA0, 1), 2, top)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, top+2)
	r.commit(wcBlock(0xA0, 1), 9000)
	r.want("before", wcBlock(0xA0, 2), headAllow, 0, types.Hash{})
	r.chain.commit(wcBlock(0xB0, top))
	r.commitOnly(wcBlock(0xA0, 5), 50)
	chVerdict(r.a.e, wcBlock(0xB0, top))
	r.chain.commit(wcBlock(0xA0, top+1))
	for range 2 {
		chVerdict(r.a.e, wcBlock(0xA0, top+2))
	}
	r.want("on the marker's chain", wcBlock(0xA0, top+2), headAllow, 0, types.Hash{})
}

// The same far below the marker, where the rows change chains on the way: they end
// no walk early, and an unfinished walk decides nothing.
func TestFarBelowTheMarkerRowsEndNoWalk(t *testing.T) {
	const top, low = 2*chMaxWalk + 100, 20
	for _, asCommit := range []bool{false, true} {
		for _, branch := range []byte{0xA0, 0xB0} {
			r := newWaitingRig(t)
			r.grow(0xA0, wcBlock(0xA0, 1), 2, top+1)
			r.grow(0xB0, wcBlock(0xA0, 1), 2, low)
			r.chain.commit(wcBlock(0xA0, top))
			r.chain.mu.Lock()
			for i := 2; i <= low; i++ {
				r.chain.canonical[uint64(i)] = wcBlock(0xB0, i)
			}
			r.chain.mu.Unlock()
			b := wcBlock(branch, low)
			if !asCommit {
				want := headAllow
				if branch == 0xB0 {
					want = headRefuse
				}
				for _, v := range []headVerdict{headWait, headWait, want, want} {
					r.want("the vote", b, v, 0, types.Hash{})
				}
				continue
			}
			r.commit(b, 50) // as the highest commit
			next := wcBlock(0xA0, top+1)
			r.want("not finished", next, headAllow, 1, types.Hash{})
			for range 3 {
				chVerdict(r.a.e, next)
			}
			if branch == 0xA0 {
				r.want("on the chain", next, headAllow, 0, types.Hash{})
			} else {
				r.want("beside it", next, headWait, 1, b)
			}
		}
	}
}

// The marker rises past the place the highest commit's walk had reached. A commit
// that waited there for its header, and is the marker now, is compared all the same.
func TestMarkerAboveThePlaceReached(t *testing.T) {
	for _, onChain := range []bool{true, false} {
		r := newWaitingRig(t)
		r.grow(0xA0, wcBlock(0xA0, 1), 2, 21)
		branch, top := byte(0xA0), wcBlock(0xA0, 20)
		if !onChain {
			branch = 0xB0
		}
		x := wcBlock(branch, 10) // beside the chain its header is not here yet
		r.commit(x, 100)
		r.commit(top, 200)
		chVerdict(r.a.e, wcBlock(0xA0, 21))
		r.header(x, 10, wcBlock(0xA0, 9))
		r.chain.mu.Lock()
		r.chain.head = x
		r.chain.mu.Unlock()
		if onChain {
			r.want("the marker is on its chain", wcBlock(0xA0, 21), headAllow, 0, types.Hash{})
		} else {
			r.want("the marker is beside it", wcBlock(0xA0, 21), headWait, 1, top)
		}
	}
}

// Rows above the commit name a branch that left below it: they do not end the walk.
func TestRowsAboveTheCommitOfAnotherBranch(t *testing.T) {
	r := newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 60)
	r.grow(0xB0, wcBlock(0xA0, 9), 10, 60)
	r.chain.commit(wcBlock(0xA0, 10))
	r.chain.mu.Lock()
	for n := 11; n <= 60; n++ {
		r.chain.canonical[uint64(n)] = wcBlock(0xB0, n)
	}
	r.chain.mu.Unlock()
	for _, n := range []int{11, 26, 27, 60} {
		r.want("beside the commit", wcBlock(0xB0, n), headRefuse, 0, types.Hash{})
		r.want("on the commit", wcBlock(0xA0, n), headAllow, 0, types.Hash{})
	}
}

// Two sources that cannot be used give one error line each, and one more when a
// source fails again after it could be used.
func TestAnErrorLineForEachChangeOfASource(t *testing.T) {
	r := newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 6)
	r.chain.commit(wcBlock(0xA0, 4))
	stored := wcBlock(0xA0, 5)
	r.dropHeader(stored)
	fail := func(err error) {
		r.chain.mu.Lock()
		r.chain.headErr = err
		r.chain.mu.Unlock()
	}
	fail(errMarkerUnreadable)
	r.a.e.mu.Lock()
	r.a.e.noteRestartCommitted(&QuorumCertificate{View: 50, BlockHash: stored})
	r.a.e.mu.Unlock()
	lines := func(what string, want uint64) {
		t.Helper()
		before := metricCommitSourceUnusable.Get()
		for range 20 {
			chVerdict(r.a.e, wcBlock(0xA0, 6))
		}
		if n := uint64(metricCommitSourceUnusable.Get() - before); n != want {
			t.Fatalf("%s: %d lines, want %d", what, n, want)
		}
	}
	lines("both fail", 2)
	fail(nil)
	lines("the marker is back", 0)
	fail(errMarkerUnreadable)
	lines("the marker fails again", 1)
	r.header(stored, 5, wcBlock(0xA0, 4))
	lines("the header came", 0)
	r.dropHeader(stored)
	lines("the header is lost again", 1)
}

// belowRig is a member with the marker at height top. The header of the block at height
// low is missing, and that block is a commit of view 5000: from the member's own stores,
// or from a peer.
func belowRig(t *testing.T, top, low int, own bool) (r *waitingRig, child, commit types.Hash) {
	r = newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, top+1)
	r.chain.commit(wcBlock(0xA0, top))
	child, commit = wcBlock(0xA0, top+1), wcBlock(0xA0, low)
	r.dropHeader(commit)
	if own {
		r.a.e.mu.Lock()
		r.a.e.noteRestartCommitted(&QuorumCertificate{View: 5000, BlockHash: commit})
		r.a.e.mu.Unlock()
	} else {
		r.commit(commit, 5000)
	}
	return r, child, commit
}

// A commit without its header is dropped only when it is from the member's own stores
// and at most maxLeadsTo parents below the marker. Otherwise its block is fetched.
func TestWhichCommitBelowTheMarkerIsDropped(t *testing.T) {
	const top = 400
	for _, tc := range []struct {
		name    string
		parents int
		own     bool
		want    headVerdict
	}{
		{"own, at the limit", maxLeadsTo, true, headAllow},
		{"own, past the limit", maxLeadsTo + 1, true, headWait},
		{"from a peer", 1, false, headWait},
	} {
		r, child, commit := belowRig(t, top, top-tc.parents, tc.own)
		r.want(tc.name, child, tc.want, 0, types.Hash{})
		if tc.want == headAllow {
			r.wantNeed()
		} else {
			r.wantNeed(commit)
		}
	}
}

// While another commit waits for its link, the one without its header still holds the
// votes. The other one on a chain of its own is the alarm once that header is here; on
// the marker's chain it leaves the list, and the votes go on.
func TestTheDropCoversNoOtherCommit(t *testing.T) {
	for _, conflict := range []bool{true, false} {
		r, child, commit := belowRig(t, 40, 39, true)
		other := wcBlock(0xA0, 30)
		if conflict {
			other = wcBlock(0xB0, 30)
			r.header(other, 30, wcBlock(0xA0, 29))
		}
		r.commit(other, 4000)
		if !conflict {
			chVerdict(r.a.e, child) // finds the other one on the marker's chain
			r.want("the other one settled", child, headAllow, 0, types.Hash{})
			continue
		}
		for range 5 {
			r.want("the header is missing", child, headWait, 1, types.Hash{})
		}
		if _, need, _ := r.a.e.WaitsForCommit(); !slices.Contains(need, commit) {
			t.Fatalf("needs %x, want %x", need, commit)
		}
		r.header(commit, 39, wcBlock(0xA0, 38))
		chVerdict(r.a.e, child)
		if v := chVerdict(r.a.e, child); v != headWait {
			t.Fatalf("after the alarm: %v", v)
		}
		if _, _, forked := r.state(); forked != other {
			t.Fatalf("alarm for %x, want %x", forked, other)
		}
	}
}

// A commit reported for its missing header and dropped later is said to be settled,
// once.
func TestTheDropOfAReportedCommitIsLogged(t *testing.T) {
	r, child, _ := belowRig(t, 40, 39, true)
	r.chain.mu.Lock()
	r.chain.headErr = errMarkerUnreadable
	r.chain.mu.Unlock()
	chVerdict(r.a.e, child)
	r.a.e.mu.Lock()
	reported := r.a.e.ch.src.storedErr
	r.a.e.mu.Unlock()
	if reported == "" {
		t.Fatal("precondition: the missing header is reported")
	}
	r.chain.mu.Lock()
	r.chain.headErr = nil
	r.chain.mu.Unlock()
	lines := testlog.Lines(t, "below the committed head", func() {
		for range 5 {
			r.want("the marker is back", child, headAllow, 0, types.Hash{})
		}
	})
	r.a.e.mu.Lock()
	defer r.a.e.mu.Unlock()
	if len(lines) != 1 || r.a.e.ch.src.storedErr != "" {
		t.Fatalf("%d lines, still reported %q", len(lines), r.a.e.ch.src.storedErr)
	}
}

// A waiting commit that takes the place above the marker keeps its own view, although a commit
// of a higher one was seen: its view is compared with those of other certificates.
func TestPromotedCommitKeepsItsView(t *testing.T) {
	r := newWaitingRig(t)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 3)
	e, c, next := r.a.e, wcBlock(0xA0, 3), types.Hash{0xCC}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ch.aboveView = 20 // of a commit that the marker passed
	e.ch.waiting.add(waitingCommit{hash: c, view: 10, walk: newLineWalk(c)})
	e.settleWaitingCommits(1, wcBlock(0xA0, 1), true)
	if e.ch.aboveMarker != c || e.commitView(c) != 10 || e.ch.aboveView != 20 {
		t.Fatalf("above %x, its view %d, the highest %d", e.ch.aboveMarker, e.commitView(c), e.ch.aboveView)
	}
	e.noteVerifiedCommit(next, 30)
	if e.ch.aboveMarker != next || e.commitView(next) != 30 || e.commitView(c) != 10 {
		t.Fatalf("above %x, view %d; the former one has view %d", e.ch.aboveMarker, e.commitView(next), e.commitView(c))
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
)

// linkRig is a member with the marker at height linkTop of a chain of real headers.
// hdrs[n] is the one at height n; beside is another block at height linkLow.
type linkRig struct {
	*waitingRig
	s      *Service
	hdrs   []*block.Header
	beside *block.Header
	child  types.Hash // of the marker's block
}

const linkTop, linkLow = 12, 4

func linkHeader(parent types.Hash, num uint64, salt byte) *block.Header {
	return &block.Header{ParentHash: parent, Number: uint256.NewInt(num), Difficulty: uint256.NewInt(0), Extra: []byte{salt}}
}

// newLinkRig leaves out the headers at the heights missing.
func newLinkRig(t *testing.T, missing ...int) *linkRig {
	r := &linkRig{waitingRig: &waitingRig{t, aaNew(t, 0, 5000, 1), newFakeCommittedChain(p1TestIdentity.GenesisHash)}}
	r.hdrs = []*block.Header{nil}
	parent := p1TestIdentity.GenesisHash
	for n := uint64(1); n <= linkTop; n++ {
		h := linkHeader(parent, n, 0)
		r.hdrs = append(r.hdrs, h)
		r.header(h.Hash(), n, parent)
		parent = h.Hash()
	}
	r.beside = linkHeader(r.hdrs[linkLow-1].Hash(), linkLow, 1)
	r.chain.commit(parent)
	r.child = types.Hash{0xCC}
	r.header(r.child, linkTop+1, parent)
	for _, n := range missing {
		r.dropHeader(r.hdrs[n].Hash())
	}
	r.a.e.SetCommittedChain(r.chain)
	h := &HotStuff{engine: r.a.e}
	r.s = &Service{engine: h}
	return r
}

// besideRow puts the row at linkLow on the other block.
func (r *linkRig) besideRow() {
	r.chain.mu.Lock()
	defer r.chain.mu.Unlock()
	r.chain.canonical[linkLow] = r.beside.Hash()
}

func (r *linkRig) hash(n int) types.Hash { return r.hdrs[n].Hash() }

func (r *linkRig) links() int {
	r.a.e.mu.Lock()
	defer r.a.e.mu.Unlock()
	return len(r.a.e.ch.links.known)
}

// waitBelow makes the block at linkLow a late commit, compared through the gaps.
func (r *linkRig) waitBelow() {
	r.besideRow()
	r.commit(r.hash(linkTop), 60)
	r.commit(r.hash(linkLow), 40)
	r.want("a commit waits on the list", r.child, headAllow, 1, types.Hash{})
}

// Each missing header is asked for, its link ends the wait at the last one, and nothing
// is asked for any more. After a restart it is asked for again.
func TestHeaderLinksEndTheWait(t *testing.T) {
	for _, missing := range [][]int{{8}, {8, 6}, {8, 7}} {
		for range 2 { // the second round is the restarted member
			r := newLinkRig(t, missing...)
			lines := testlog.Lines(t, "a header the committed head rule needs is missing", func() {
				r.waitBelow()
				for i, n := range missing {
					for range 3 {
						r.wantNeed(r.hash(n))
					}
					ended := testlog.Lines(t, "waitEnded=true", func() { r.s.NotifyCommittedHeader(r.hdrs[n]) })
					if last := i == len(missing)-1; len(ended) == 1 != last {
						t.Fatalf("missing %v, link %d: %d lines of an ended wait", missing, n, len(ended))
					}
				}
			})
			if len(lines) != len(missing) {
				t.Fatalf("missing %v: %d lines for the first requests", missing, len(lines))
			}
			r.wantNeed()
			r.want("settled", r.child, headAllow, 0, types.Hash{})
		}
	}
}

// The vote rule for a block below the marker: held at the gap, then allowed for good.
func TestHeaderLinkEndsAHeldVote(t *testing.T) {
	r := newLinkRig(t, 8)
	r.besideRow()
	r.want("at the gap", r.hash(linkLow), headWait, 0, types.Hash{})
	r.wantNeed(r.hash(8))
	r.s.NotifyCommittedHeader(r.hdrs[8])
	for range 3 {
		r.want("with the link", r.hash(linkLow), headAllow, 0, types.Hash{})
		r.wantNeed()
	}
	r.header(r.beside.Hash(), linkLow, r.beside.ParentHash)
	r.want("the block beside it", r.beside.Hash(), headRefuse, 0, types.Hash{})
}

// A commit beside the marker's chain is the alarm, whether the link is on the way to it
// or is the commit's own.
func TestConflictThroughAHeaderLink(t *testing.T) {
	r := newLinkRig(t, 8)
	r.header(r.beside.Hash(), linkLow, r.beside.ParentHash)
	r.besideRow()
	r.chain.mu.Lock()
	r.chain.canonical[linkLow] = types.Hash{0xDD} // names neither
	r.chain.mu.Unlock()
	r.commit(r.hash(linkTop), 60)
	r.commit(r.beside.Hash(), 40)
	r.want("at the gap", r.child, headAllow, 1, types.Hash{})
	r.wantNeed(r.hash(8))
	r.s.NotifyCommittedHeader(r.hdrs[8])
	r.want("the other block is there", r.child, headWait, 1, r.beside.Hash())

	r = newLinkRig(t)
	r.commit(r.beside.Hash(), 5000)
	r.want("no header of the commit", r.child, headWait, 0, types.Hash{})
	r.wantNeed(r.beside.Hash())
	r.s.NotifyCommittedHeader(r.beside)
	r.want("the commit is beside the chain", r.child, headWait, 0, r.beside.Hash())
}

// The highest verified commit without its header: on the marker's chain its link ends
// the wait. Above the marker no link is taken, the block is imported.
func TestHeaderLinkOfTheHighestCommit(t *testing.T) {
	r := newLinkRig(t, linkLow)
	r.commit(r.hash(linkLow), 5000)
	r.want("no header of it", r.child, headWait, 0, types.Hash{})
	r.wantNeed(r.hash(linkLow))
	r.s.NotifyCommittedHeader(r.hdrs[linkLow])
	r.want("on the chain", r.child, headAllow, 0, types.Hash{})
	r.wantNeed()

	r = newLinkRig(t)
	above := linkHeader(r.hash(linkTop), linkTop+1, 2)
	r.commit(above.Hash(), 5000)
	r.want("above the marker", r.child, headWait, 0, types.Hash{})
	r.s.NotifyCommittedHeader(above)
	r.want("still", r.child, headWait, 0, types.Hash{})
	r.wantNeed(above.Hash())
}

// A header that was not asked for changes nothing, nor does one that carries the hash
// asked for without being its header, or one at another height than the walk's.
func TestOtherHeadersGiveNoLink(t *testing.T) {
	r := newLinkRig(t, 8)
	r.waitBelow()
	r.wantNeed(r.hash(8))
	forged := linkHeader(r.beside.Hash(), 8, 3)
	forged.SetHash(r.hash(8))
	noNumber := block.CopyHeader(r.hdrs[8])
	noNumber.Number = nil
	for name, h := range map[string]*block.Header{"beside": r.beside, "forged": forged, "another of the chain": r.hdrs[7], "no number": noNumber, "none": nil} {
		r.s.NotifyCommittedHeader(h)
		if r.links() != 0 {
			t.Fatalf("%s: a link was taken", name)
		}
	}
	r.a.e.mu.Lock()
	r.a.e.ch.gapNum++
	r.a.e.mu.Unlock()
	r.s.NotifyCommittedHeader(r.hdrs[8])
	if r.links() != 0 {
		t.Fatal("a link was taken at another height")
	}
	r.want("still waiting", r.child, headAllow, 1, types.Hash{})
	r.wantNeed(r.hash(8))
}

// A link answers only the walk: the block counts neither as here nor as imported or
// checked, and its parent is not known to the votes' own conditions.
func TestHeaderLinkIsNoBlock(t *testing.T) {
	r := newLinkRig(t, 8)
	r.waitBelow()
	r.wantNeed(r.hash(8))
	r.s.NotifyCommittedHeader(r.hdrs[8])
	e, h := r.a.e, r.hash(8)
	e.mu.Lock()
	_, _, linked := e.headerOrLink(h)
	_, parent := e.headParentOrStored(h)
	_, _, stored := e.ch.chain.HeaderInfo(h)
	known := e.importedBlocks[h] || e.checkedBlocks[h]
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 4000, BlockHash: h})
	e.mu.Unlock()
	if !linked || parent || stored || known {
		t.Fatalf("linked %v; parent %v, stored %v, imported or checked %v", linked, parent, stored, known)
	}
	if !e.lockMissing(h) {
		t.Fatal("the lock's block counts as here")
	}
}

// Commits that are all known before their blocks: the links go once the headers are stored,
// and thousands of commits later two that come in the wrong order still get their places.
func TestLinksOfOrdinaryCommitsGo(t *testing.T) {
	r := newLinkRig(t)
	e, parent, num := r.a.e, r.hash(linkTop), uint64(linkTop)
	next := func() *block.Header {
		num++
		h := linkHeader(parent, num, 0)
		parent = h.Hash()
		return h
	}
	here := func(h *block.Header) {
		r.header(h.Hash(), h.Number.Uint64(), h.ParentHash)
		e.mu.Lock()
		e.importedBlocks[h.Hash()] = true
		e.mu.Unlock()
	}
	for range 5 * maxHeaderLinks {
		h := next()
		r.commit(h.Hash(), ViewNumber(100+num))
		if hold, _ := e.HoldCommittedBlock(h); hold {
			t.Fatalf("held at %d", num)
		}
		here(h)
		if err := e.commitPlace(h.Hash()); err != nil {
			t.Fatal(err)
		}
		r.chain.commit(h.Hash())
		if n := r.links(); n > maxHeaderLinks {
			t.Fatalf("%d links at %d", n, num)
		}
	}
	low, _, high := next(), next(), next()
	r.commit(high.Hash(), ViewNumber(100+num))
	r.commit(low.Hash(), ViewNumber(98+num))
	for _, h := range []*block.Header{high, low} {
		if hold, _ := e.HoldCommittedBlock(h); hold {
			t.Fatalf("%d is held", h.Number.Uint64())
		}
		if e.mu.Lock(); !e.onlyLinked(h.Hash()) {
			t.Fatalf("%d has no link", h.Number.Uint64())
		}
		e.mu.Unlock()
	}
}

// More links than the bound, all needed: a commit far below the marker with no header in
// between. Each is asked for and taken, and the wait ends. The next links make those go
// that the marker has passed.
func TestNeededLinksAlwaysGetIn(t *testing.T) {
	const missing = 3 * maxHeaderLinks
	r := newLinkRig(t)
	low := linkHeader(r.hash(linkTop), linkTop+1, 0)
	r.header(low.Hash(), linkTop+1, low.ParentHash)
	hdrs := []*block.Header{low}
	for i := uint64(1); i <= missing+1; i++ {
		hdrs = append(hdrs, linkHeader(hdrs[i-1].Hash(), linkTop+1+i, 0))
	}
	marker := hdrs[missing+1]
	r.header(marker.Hash(), marker.Number.Uint64(), marker.ParentHash)
	child := types.Hash{0xCD}
	r.header(child, marker.Number.Uint64()+1, marker.Hash())
	r.chain.mu.Lock()
	r.chain.canonical[marker.Number.Uint64()], r.chain.head = marker.Hash(), marker.Hash()
	r.chain.canonical[linkTop+1] = types.Hash{0xDD} // names another block, so the headers decide
	r.chain.mu.Unlock()
	r.commit(marker.Hash(), 9000)
	r.commit(low.Hash(), 40)
	for i := missing; i > 0; i-- {
		var need []types.Hash
		for range missing/chMaxWalk + 2 { // a check reads a bounded number of headers
			if _, need, _ = r.a.e.WaitsForCommit(); len(need) > 0 {
				break
			}
		}
		if !slices.Equal(need, []types.Hash{hdrs[i].Hash()}) {
			t.Fatalf("header %d: asked for %x with %d links", i, need, r.links())
		}
		r.s.NotifyCommittedHeader(hdrs[i])
	}
	r.want("the wait ended", child, headAllow, 0, types.Hash{})
	if n := r.links(); n != missing {
		t.Fatalf("%d links, want %d", n, missing)
	}
	r.a.e.mu.Lock()
	r.a.e.dropLinks()
	r.a.e.mu.Unlock()
	if n := r.links(); n != 0 {
		t.Fatalf("%d links kept that nothing needs", n)
	}
	r.want("without them", child, headAllow, 0, types.Hash{})
}

// Each round asks for the header of one waiting commit, in turn: one that nobody serves
// does not keep the other back. A link taken that way settles the commit, or is the alarm.
func TestWaitingCommitsAreAskedForInTurn(t *testing.T) {
	for _, beside := range []bool{false, true} {
		r := newLinkRig(t, linkLow)
		low := r.hdrs[linkLow]
		if beside {
			low = r.beside
		}
		lost := []types.Hash{{0xE1}, {0xE2}}
		r.commit(r.hash(linkTop), 60)
		r.commit(lost[0], 30)
		r.commit(low.Hash(), 40)
		r.commit(lost[1], 50)
		var got []types.Hash
		r.s.commitAsk = commitAsk{source: func(context.Context) []TipCommitQC { return nil }, fetch: func(h types.Hash) { got = append(got, h) }}
		r.s.ctx = context.Background()
		for range 6 {
			r.s.askForCommit()
		}
		want := []types.Hash{lost[0], low.Hash(), lost[1], lost[0], low.Hash(), lost[1]}
		if !beside { // its hash is met among the headers below the marker, so it is settled
			want = []types.Hash{lost[0], lost[1], lost[0], lost[1], lost[0], lost[1]}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("asked for %x, want %x", got, want)
		}
		r.s.NotifyCommittedHeader(low)
		if !beside {
			r.want("settled", r.child, headAllow, 2, types.Hash{})
		} else {
			r.want("beside", r.child, headWait, 3, low.Hash())
		}
		got = nil
		for range 2 {
			r.s.askForCommit()
		}
		if both := len(got) == 2 && slices.Contains(got, lost[0]) && slices.Contains(got, lost[1]); both == beside || beside && len(got) != 0 {
			t.Fatalf("then asked for %x", got)
		}
	}
}

// The highest commit is followed down to the marker's height. The block there has no
// header here, but its child names it: another one than the marker is the alarm.
func TestBlockAtTheMarkersHeightNeedsNoHeader(t *testing.T) {
	r := newLinkRig(t)
	halts := 0
	r.a.e.setForkHalt(func(string) { halts++ })
	other := linkHeader(r.hash(linkTop-1), linkTop, 7)
	child := linkHeader(other.Hash(), linkTop+1, 7)
	top := linkHeader(child.Hash(), linkTop+2, 7)
	for _, h := range []*block.Header{child, top} {
		r.header(h.Hash(), h.Number.Uint64(), h.ParentHash)
	}
	r.commit(top.Hash(), 5000)
	r.want("another block", types.Hash{0xCD}, headWait, 0, top.Hash())
	if halts != 1 {
		t.Fatalf("%d halts", halts)
	}

	r = newLinkRig(t, linkTop) // the marker's own header is missing
	r.a.e.setForkHalt(func(string) { t.Error("halted") })
	r.header(r.child, linkTop+1, r.hash(linkTop))
	r.commit(r.child, 5000)
	if _, _, forked := r.state(); forked != (types.Hash{}) {
		t.Fatal("the marker itself is the alarm")
	}
}

// While the marker cannot be read, no link is taken: whether the block is at or below it
// is not known. It is taken once the marker is here.
func TestNoHeaderLinkWithoutTheMarker(t *testing.T) {
	r := newLinkRig(t, 8)
	r.waitBelow()
	r.wantNeed(r.hash(8))
	for _, err := range []error{errMarkerUnreadable, errors.New("read failed"), nil} {
		r.chain.mu.Lock()
		r.chain.headErr = err
		r.chain.mu.Unlock()
		r.s.NotifyCommittedHeader(r.hdrs[8])
		if n := r.links(); (n == 1) != (err == nil) {
			t.Fatalf("marker error %v: %d links", err, n)
		}
	}
	r.want("settled", r.child, headAllow, 0, types.Hash{})
}

// The votes that are held are looked at in the step that takes a link, not at the next
// tick of a timer.
func TestHeaderLinkLooksAtTheHeldVotes(t *testing.T) {
	r := newLinkRig(t, 8)
	r.waitBelow()
	r.wantNeed(r.hash(8))
	e := r.a.e
	hold := func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.ch.heldCommit = &PrepareQCMsg{View: 99} // of another view: a look drops both
		e.ch.prepareWait, e.ch.prepareWaitView = true, 99
	}
	held := func() (commit, prepare bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.ch.heldCommit != nil, e.ch.prepareWait
	}
	hold()
	r.s.NotifyCommittedHeader(r.beside)
	if commit, prepare := held(); !commit || !prepare {
		t.Fatal("a header that gives no link had the votes looked at")
	}
	r.s.NotifyCommittedHeader(r.hdrs[8])
	if commit, prepare := held(); commit || prepare {
		t.Fatalf("not looked at: second vote %v, first vote %v", commit, prepare)
	}
}

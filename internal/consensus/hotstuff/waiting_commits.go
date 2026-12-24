// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The verified commits that wait for their link, profile 1 only.
//
// The vote rule holds a vote against the highest verified commit (aboveMarker).
// A commit below it is not forgotten: it stays on a list until headers or the
// canonical chain show it on the chain of a later commit. Shown beside that
// chain, it is an alarm and no block gets a vote any more. Views and heights
// alone never remove a commit from the list. The list is in memory only: after a
// restart it begins anew from the record and the certificates that come. The alarm
// becomes the durable halt (found_fork.go).
//
// Below the marker the marker's own headers say what is committed. Where one is
// missing, a canonical row that names the commit counts too. A row that names
// another block shows nothing, as it can be left from another chain: the commit
// waits and the header is fetched.

package hotstuff

import (
	"fmt"
	"math"
	"slices"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

const (
	// maxWaitingCommits bounds the list. Past it an entry in the middle goes: it
	// could only have raised the alarm.
	maxWaitingCommits = 1024
	// waitingCommitsPerCheck bounds the entries one vote check reads headers for.
	waitingCommitsPerCheck = 16
)

// lineWalk is how far the headers of a commit were followed towards genesis.
type lineWalk struct {
	next   types.Hash // the block to read next
	lowest uint64     // the lowest height whose block is known, MaxUint64 before the first
}

func newLineWalk(from types.Hash) lineWalk { return lineWalk{next: from, lowest: math.MaxUint64} }

// waitingCommit is a verified commit below aboveMarker. walk is the one it had
// when it was the highest itself.
type waitingCommit struct {
	hash types.Hash
	view ViewNumber
	walk lineWalk
	// num is its height, once placed (its header was found).
	num    uint64
	placed bool
	// late: its header is not here and its view is not above the one of the marker's commit.
	// It holds no vote and is only compared (late_commits.go); looked: in a pass already.
	late, looked bool
}

// markerPass goes down the marker's headers once for all commits below the marker:
// top is the marker it stands for, at the block reached.
type markerPass struct {
	top, at     types.Hash
	topNum, num uint64
}

// waitingCommits is the list, by rising view.
type waitingCommits struct {
	list  []waitingCommit
	index map[types.Hash]struct{}
	turn  int  // the entry the next check begins with
	asked int  // the entry the next request for a header begins with
	full  bool // an entry was given up since the list was last below its bound
	pass  markerPass

	// Of the late ones.
	lateFull  bool
	lateAsked int // as asked
	lateTurn  bool
	latePass  latePass
}

func (w *waitingCommits) add(c waitingCommit) {
	if _, ok := w.index[c.hash]; ok {
		return
	}
	if c.late {
		w.roomForLate()
	} else if middle := w.middle(); middle >= 0 {
		if !w.full {
			w.full = true
			log.Warn("hotstuff: too many commits wait for their link, one of them is no longer compared",
				"block", w.list[middle].hash, "view", w.list[middle].view, "limit", maxWaitingCommits)
		}
		w.removeAt(middle)
	} else {
		w.full = false
	}
	if w.index == nil {
		w.index = make(map[types.Hash]struct{})
	}
	w.index[c.hash] = struct{}{}
	at := len(w.list)
	for at > 0 && w.list[at-1].view > c.view {
		at--
	}
	w.list = slices.Insert(w.list, at, c)
}

// middle is the entry to give up when the list is full, -1 while there is room. The late
// ones do not count: they have a bound of their own.
func (w *waitingCommits) middle() int {
	if len(w.list) < maxWaitingCommits {
		return -1
	}
	var others []int
	for i, c := range w.list {
		if !c.late {
			others = append(others, i)
		}
	}
	if len(others) < maxWaitingCommits {
		return -1
	}
	return others[len(others)/2]
}

func (w *waitingCommits) removeAt(i int) {
	delete(w.index, w.list[i].hash)
	w.list = slices.Delete(w.list, i, i+1)
}

func (w *waitingCommits) remove(h types.Hash) (c waitingCommit, ok bool) {
	if _, ok := w.index[h]; !ok {
		return waitingCommit{}, false
	}
	i := slices.IndexFunc(w.list, func(c waitingCommit) bool { return c.hash == h })
	c = w.list[i]
	w.removeAt(i)
	return c, true
}

// nextUnplacedCommit is one waiting commit whose header is not here, a different one with
// each call, so that one nobody serves does not keep the others back. Where the header
// is at or below the marker its link is taken, above it the block is imported, and asked
// for until it is, or held back (known_commits.go). The late ones hold nothing and get
// every second call while others wait. After a restart the list is empty and nothing is
// asked for.
func (e *ConsensusEngine) nextUnplacedCommit() (h types.Hash, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil || e.ch.forked != (types.Hash{}) {
		return types.Hash{}, false
	}
	w := &e.ch.waiting
	w.lateTurn = !w.lateTurn
	for _, late := range []bool{!w.lateTurn, w.lateTurn} {
		asked := &w.asked
		if late {
			asked = &w.lateAsked
		}
		for i := range w.list {
			at := (*asked + i) % len(w.list)
			if h = w.list[at].hash; w.list[at].late != late {
				continue
			}
			if _, _, known := e.headerOrLink(h); !known || e.onlyLinked(h) {
				*asked = at + 1
				if m := e.missingLink(h); m != (types.Hash{}) {
					h = m
				}
				e.askForHeader(nil, h, 0)
				return h, true
			}
		}
	}
	return types.Hash{}, false
}

// noteVerifiedCommit takes a verified commit into the vote rule: the highest
// becomes aboveMarker, the others wait below it. Caller must hold e.mu.
func (e *ConsensusEngine) noteVerifiedCommit(h types.Hash, view ViewNumber) {
	if h == e.ch.aboveMarker {
		return
	}
	if e.passedByMarker(h, view) {
		e.ch.waiting.add(waitingCommit{hash: h, view: view, walk: newLineWalk(h), late: true})
		return
	}
	if view < e.ch.aboveView {
		// It comes late, so the walks may have passed its height: begin again. The
		// marker may have passed the higher one since; this one waits all the same.
		e.ch.waiting.add(waitingCommit{hash: h, view: view, walk: newLineWalk(h)})
		e.ch.aboveWalk = newLineWalk(e.ch.aboveMarker)
		for i := range e.ch.waiting.list {
			e.ch.waiting.list[i].walk = newLineWalk(e.ch.waiting.list[i].hash)
		}
		return
	}
	if e.ch.aboveMarker != (types.Hash{}) {
		e.ch.waiting.add(waitingCommit{hash: e.ch.aboveMarker, view: e.ch.aboveView, walk: e.ch.aboveWalk})
	}
	e.ch.waiting.remove(h)
	e.ch.aboveMarker, e.ch.aboveView, e.ch.aboveWalk = h, view, newLineWalk(h)
}

// passedByMarker reports whether h, not the marker, has no header here and view is not above
// the one of the marker's commit. As long as nothing is known of that, nothing is passed.
// Caller must hold e.mu.
func (e *ConsensusEngine) passedByMarker(h types.Hash, view ViewNumber) bool {
	if e.ch.chain == nil || view > e.markerViewAtLeast() || h == e.canonicalHeadHash() {
		return false
	}
	_, _, here := e.headerOrLink(h)
	return !here
}

// settleWaitingCommits follows the chain of aboveMarker down to the canonical one,
// which it must meet, and looks for the waiting commits on both. A header of the
// first is read once, unless a commit comes late. A waiting commit above the marker
// becomes aboveMarker when there is none. Caller must hold e.mu.
func (e *ConsensusEngine) settleWaitingCommits(markerNum uint64, marker types.Hash, present bool) {
	w := &e.ch.waiting
	if present && len(w.list) > 0 {
		e.setLate(e.markerViewAtLeast())
	}
	if e.ch.aboveMarker != (types.Hash{}) {
		if at := &e.ch.aboveWalk; present && at.lowest <= markerNum && at.next != marker {
			// The marker rose past the place reached, so it is compared from the top.
			e.ch.aboveWalk = newLineWalk(e.ch.aboveMarker)
		}
		for steps := 0; steps <= chMaxWalk; steps++ {
			at := &e.ch.aboveWalk
			if c, ok := w.remove(at.next); ok && c.walk.lowest != math.MaxUint64 {
				*at = c.walk // from here it was followed before
				continue
			}
			n, parent, ok := e.headerOrLink(at.next)
			if !ok {
				if present && at.lowest == markerNum+1 && at.next != marker {
					// Its child is here, so its height is known: the marker's.
					e.noteForkedCommit(e.ch.aboveMarker, markerNum, marker, marker)
				}
				break
			}
			at.lowest = n
			if present && n <= markerNum {
				// The marker's chain answers from here on.
				if n == markerNum {
					if at.next != marker {
						e.noteForkedCommit(e.ch.aboveMarker, n, marker, marker)
					}
				} else if v, other := e.belowOnChain(at.next, n, marker, markerNum); v == headRefuse {
					e.noteForkedCommit(e.ch.aboveMarker, n, other, marker)
				}
				break
			}
			if n == 0 {
				break
			}
			at.next = parent
		}
		if at := &e.ch.aboveWalk; !present && at.lowest <= 1 {
			if _, genesis, _, ok := e.commitBase(); ok && at.next != genesis {
				e.noteForkedCommit(e.ch.aboveMarker, 0, genesis, genesis)
			}
		}
		if len(w.list) > 0 && (!present && e.ch.aboveWalk.lowest <= 1 || present && e.ch.aboveWalk.next == marker) {
			if c, evidence := e.passedOver(e.ch.aboveMarker, e.ch.aboveView, w.list); evidence != "" {
				e.ch.fork.said = evidence
				e.noteForkedCommit(c.hash, 0, e.ch.aboveMarker, e.ch.aboveMarker)
			}
		}
	}
	for range min(waitingCommitsPerCheck, len(w.list)) {
		if w.turn >= len(w.list) {
			w.turn = 0
		}
		c := &w.list[w.turn]
		if !c.placed {
			c.num, _, c.placed = e.headerOrLink(c.hash)
		}
		if !c.placed || present && c.num <= markerNum {
			w.turn++ // below the marker: settleBelowMarker
			continue
		}
		if e.ch.aboveMarker == (types.Hash{}) {
			// aboveView stays: it is the highest view seen.
			e.ch.aboveMarker, e.ch.aboveWalk = c.hash, newLineWalk(c.hash)
			w.removeAt(w.turn)
			continue
		} else if c.num >= e.ch.aboveWalk.lowest {
			e.noteForkedCommit(c.hash, c.num, e.ch.aboveMarker, e.ch.aboveMarker)
		}
		w.turn++
	}
	if present {
		e.settleBelowMarker(markerNum, marker)
	}
}

// commitBase is the block that the known commits are placed on, with the view of its
// commit: the marker, or genesis on a chain without one while nothing was committed here. A
// marker without a certificate at hand is no base: the view in its header can be an earlier
// one, and a commit of a view between the two is below the marker. A
// member that did commit gets its marker at the start (writeMissingMarker). Caller must hold
// e.mu.
func (e *ConsensusEngine) commitBase() (num uint64, h types.Hash, view ViewNumber, ok bool) {
	num, h, present, err := e.readMarker()
	if err != nil {
		return 0, h, 0, false
	}
	if present {
		view = e.markerCommitView()
		return num, h, view, view != 0
	}
	if e.persistedCommitted.View != 0 {
		return 0, h, 0, false
	}
	if at, err := e.ch.chain.AtGenesis(); err != nil || !at {
		if at, err = e.onlyGenesisCommitted(); err != nil || !at {
			return 0, h, 0, false
		}
	}
	h, ok = e.ch.chain.CanonicalHash(0)
	return 0, h, 0, ok
}

// passedOver returns a known commit without a header that is not on the chain of top, a
// block with a verified certificate of view whose headers lead down to the base. Members
// locked on a commit are in every later certificate, so a commit of a view between those of
// the base and of top is on that chain, or these are two chains. A certificate of an earlier
// view than the commit shows nothing. Without the view of the base the member goes on
// waiting for the header. Caller must hold e.mu.
func (e *ConsensusEngine) passedOver(top types.Hash, view ViewNumber, open []waitingCommit) (c waitingCommit, evidence string) {
	num, base, baseView, ok := e.commitBase()
	if !ok || e.ch.forked != (types.Hash{}) {
		return c, ""
	}
	open = slices.DeleteFunc(slices.Clone(open), func(c waitingCommit) bool {
		if c.view <= baseView || c.view >= view {
			return true
		}
		_, _, here := e.headerOrLink(c.hash)
		return here
	})
	if len(open) == 0 {
		return c, ""
	}
	// The base is looked for with them: only a chain that leads to it shows anything.
	rest := e.followDown(top, append(open, waitingCommit{hash: base}), num)
	if len(rest) == 0 || slices.ContainsFunc(rest, func(c waitingCommit) bool { return c.hash == base }) {
		return c, ""
	}
	c = rest[0]
	return c, fmt.Sprintf("source: a verified commit is not on the chain of a later certificate\ncommit: block %s view %d, its header is not here\n"+
		"later certificate: block %s view %d\nthe headers of the later one lead to the committed head %s number %d view %d without the first one",
		c.hash.Hex(), uint64(c.view), top.Hex(), uint64(view), base.Hex(), num, uint64(baseView))
}

// belowTheLock looks at the lock while a commit has no header here. missing is the first
// block without a header below the lock's. leftOut: the lock is of a later view and its
// headers lead down without the commit. The lock is mostly a certificate of the first round,
// so the votes are held and it is said, and the halt waits for the commit's header. Caller
// must hold e.mu.
func (e *ConsensusEngine) belowTheLock() (missing types.Hash, leftOut string) {
	open := slices.DeleteFunc(e.openCommits(types.Hash{}, e.canonicalHeadHash()), func(c waitingCommit) bool {
		_, _, here := e.headerOrLink(c.hash)
		return here || c.late
	})
	lock := e.highestLock()
	if len(open) == 0 || lock.View == 0 || e.heldCommit(lock.BlockHash) {
		return types.Hash{}, ""
	}
	if missing = e.missingLink(lock.BlockHash); missing != (types.Hash{}) {
		return missing, ""
	}
	_, leftOut = e.passedOver(lock.BlockHash, lock.View, open)
	return types.Hash{}, leftOut
}

// markerCommitView is the view of a verified commit of the marker's block, 0 if none is at
// hand. Caller must hold e.mu.
func (e *ConsensusEngine) markerCommitView() ViewNumber {
	if e.ch.chain == nil {
		return 0
	}
	_, marker, present, err := e.readMarker()
	if err != nil || !present {
		return 0
	}
	for _, qc := range []*QuorumCertificate{&e.persistedCommitted, e.roundState.LastCommittedQC()} {
		if qc.BlockHash == marker {
			return qc.View
		}
	}
	if k := e.ch.src.known; k.hash == marker {
		return k.view
	}
	return 0
}

// markerViewAtLeast is a view that the marker's commit is not below: its own, or without a
// certificate at hand the one its header was sealed for. A commit of a view up to that is
// passed by the marker. One of a view above it may be passed too, and holds the votes until
// its header or the certificate is here. It is no view of a commit and shows no fork. Caller
// must hold e.mu.
func (e *ConsensusEngine) markerViewAtLeast() ViewNumber {
	if view := e.markerCommitView(); view != 0 || e.ch.chain == nil {
		return view
	}
	_, marker, present, err := e.readMarker()
	if c, ok := e.ch.chain.(headerExtraReader); ok && err == nil && present {
		return c.HeaderView(marker)
	}
	return 0
}

// heldByLower returns a waiting commit that a vote for h waits for: its header is not here
// or it is above the marker, and h is not shown to stand on it. A higher commit does not
// set it aside. Caller must hold e.mu.
func (e *ConsensusEngine) heldByLower(h types.Hash) (types.Hash, bool) {
	if !e.profile1() || len(e.ch.waiting.list) == 0 {
		return types.Hash{}, false
	}
	num, _, _, err := e.readMarker()
	if err != nil {
		return types.Hash{}, true
	}
	open := slices.DeleteFunc(slices.Clone(e.ch.waiting.list), func(c waitingCommit) bool {
		return c.late || c.placed && c.num <= num // settleWaitingCommits looks for the headers, some in each check
	})
	for steps := 0; len(open) > 0 && steps <= chMaxWalk; steps++ {
		if h == e.ch.aboveMarker {
			h = e.ch.aboveWalk.next // no waiting commit is between the two
		}
		open = slices.DeleteFunc(open, func(c waitingCommit) bool { return c.hash == h })
		n, _, here := e.headerOrLink(h)
		parent, ok := e.parentForWalk(h)
		if !ok || here && n <= num {
			break
		}
		h = parent
	}
	if len(open) == 0 {
		return types.Hash{}, false
	}
	return open[0].hash, true
}

// gapBelowHighest reports whether the known links do not lead from the highest commit down
// to the marker, or to genesis on a chain without one: the block missing there may be
// another commit's or show two chains. Where neither is known there is nothing to lead to.
// Caller must hold e.mu.
func (e *ConsensusEngine) gapBelowHighest() bool {
	if !e.profile1() || e.ch.aboveMarker == (types.Hash{}) {
		return false
	}
	num, base, present, err := e.readMarker()
	if err != nil {
		return false
	}
	if !present {
		var ok bool
		if num, base, _, ok = e.commitBase(); !ok {
			return false
		}
	}
	// aboveWalk went down to next already. An own link counts too: a block is executed
	// before its header is written.
	return len(e.followDown(e.ch.aboveWalk.next, []waitingCommit{{hash: base}}, num)) != 0
}

// settleBelowMarker looks for the placed commits at or below the marker on its
// chain: there they are forgotten, another block there is the alarm. One check reads
// at most chMaxWalk headers and the next goes on from there. A commit above the
// place reached waits until this pass can show nothing more; then a new one begins.
// Caller must hold e.mu.
func (e *ConsensusEngine) settleBelowMarker(markerNum uint64, marker types.Hash) {
	w := &e.ch.waiting
	p := &w.pass
	open := make(map[uint64]bool) // the heights still to compare
	for _, c := range w.list {
		if c.placed && c.num <= markerNum {
			open[c.num] = true
		}
	}
	if e.ch.forked != (types.Hash{}) || len(open) == 0 {
		*p = markerPass{}
		return
	}
	steps := 0
	if p.top != marker {
		// The pass stands for a marker above the old one when that is its ancestor.
		at, num := marker, markerNum
		for ok := p.top != (types.Hash{}); ok && num > p.topNum && steps < chMaxWalk; steps++ {
			if at, ok = e.parentForWalk(at); ok {
				num--
			}
		}
		if at == p.top && num == p.topNum {
			p.top, p.topNum = marker, markerNum
		} else {
			*p = markerPass{marker, marker, markerNum, markerNum}
		}
	}
	// settle compares the commits at height n with the block there.
	settle := func(n uint64, there types.Hash) {
		delete(open, n)
		for i := len(w.list) - 1; i >= 0; i-- {
			if c := w.list[i]; !c.placed || c.num != n {
				continue
			} else if c.hash == there {
				w.removeAt(i)
			} else {
				e.noteForkedCommit(c.hash, n, there, marker)
			}
		}
	}
	for len(open) > 0 {
		if open[p.num] {
			settle(p.num, p.at)
			continue
		}
		above, below := false, false
		for n := range open {
			above, below = above || n > p.num, below || n < p.num
		}
		if below {
			if steps++; steps > chMaxWalk {
				return
			}
			if parent, ok := e.parentForWalk(p.at); ok {
				p.at, p.num = parent, p.num-1
				continue
			}
			for n := range open {
				if n >= p.num {
					continue
				}
				if row, ok := e.ch.chain.CanonicalHash(n); !ok {
					continue
				} else if i := slices.IndexFunc(w.list, func(c waitingCommit) bool { return c.hash == row }); i >= 0 {
					w.removeAt(i)
					delete(open, n)
				} else {
					e.ch.gap, e.ch.gapNum = p.at, p.num
				}
			}
		}
		if !above {
			return
		}
		p.at, p.num = marker, markerNum
	}
}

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
	// late: a commit of a later view was known before it.
	late bool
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
	// changes counts the entries added and removed (other_chain.go).
	changes uint64
}

func (w *waitingCommits) add(c waitingCommit) {
	if _, ok := w.index[c.hash]; ok {
		return
	}
	if len(w.list) >= maxWaitingCommits {
		if !w.full {
			w.full = true
			log.Warn("hotstuff: too many commits wait for their link, one of them is no longer compared",
				"block", w.list[len(w.list)/2].hash, "view", w.list[len(w.list)/2].view, "limit", maxWaitingCommits)
		}
		w.removeAt(len(w.list) / 2)
	} else {
		w.full = false
	}
	if w.index == nil {
		w.index = make(map[types.Hash]struct{})
	}
	w.index[c.hash] = struct{}{}
	w.changes++
	at := len(w.list)
	for at > 0 && w.list[at-1].view > c.view {
		at--
	}
	w.list = slices.Insert(w.list, at, c)
}

func (w *waitingCommits) removeAt(i int) {
	w.changes++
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
// for until it is, or held back (known_commits.go). After a
// restart the list is empty and nothing is asked for.
func (e *ConsensusEngine) nextUnplacedCommit() (h types.Hash, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil || e.ch.forked != (types.Hash{}) {
		return types.Hash{}, false
	}
	w := &e.ch.waiting
	for i := range w.list {
		at := (w.asked + i) % len(w.list)
		if c := &w.list[at]; !c.placed || !c.late {
			if _, _, known := e.headerOrLink(c.hash); !known || !c.late && e.onlyLinked(c.hash) {
				w.asked = at + 1
				h = c.hash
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
	if view < e.ch.aboveView {
		// It comes late, so the walks may have passed its height: begin again. The
		// marker may have passed the higher one since; this one waits all the same.
		e.ch.waiting.add(waitingCommit{hash: h, view: view, walk: newLineWalk(h), late: true})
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

// settleWaitingCommits follows the chain of aboveMarker down to the canonical one,
// which it must meet, and looks for the waiting commits on both. A header of the
// first is read once, unless a commit comes late. A waiting commit above the marker
// becomes aboveMarker when there is none. Caller must hold e.mu.
func (e *ConsensusEngine) settleWaitingCommits(markerNum uint64, marker types.Hash, present bool) {
	w := &e.ch.waiting
	if e.ch.aboveMarker != (types.Hash{}) {
		if present && e.ch.aboveWalk.lowest < markerNum {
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

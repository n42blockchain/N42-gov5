// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The verified commits that wait for their link, profile 1 only.
//
// The vote rule holds a vote against the highest verified commit (aboveMarker).
// A commit below it is not forgotten: it stays on a list until headers or the
// canonical chain show it on the chain of a later commit. Shown beside that
// chain, it is an alarm and no block gets a vote any more. Views and heights
// alone never remove a commit from the list. The list and the alarm are in memory
// only: after a restart both begin anew from the record and the certificates that
// come.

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
}

// waitingCommits is the list, by rising view.
type waitingCommits struct {
	list  []waitingCommit
	index map[types.Hash]struct{}
	turn  int  // the entry the next check begins with
	full  bool // an entry was given up since the list was last below its bound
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
	at := len(w.list)
	for at > 0 && w.list[at-1].view > c.view {
		at--
	}
	w.list = slices.Insert(w.list, at, c)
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

// noteVerifiedCommit takes a verified commit into the vote rule: the highest
// becomes aboveMarker, the others wait below it. Caller must hold e.mu.
func (e *ConsensusEngine) noteVerifiedCommit(h types.Hash, view ViewNumber) {
	if h == e.ch.aboveMarker {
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
		e.ch.waiting.add(waitingCommit{e.ch.aboveMarker, e.ch.aboveView, e.ch.aboveWalk})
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
		for steps := 0; steps <= chMaxWalk; steps++ {
			at := &e.ch.aboveWalk
			if c, ok := w.remove(at.next); ok && c.walk.lowest != math.MaxUint64 {
				*at = c.walk // from here it was followed before
				continue
			}
			n, parent, ok := e.ch.chain.HeaderInfo(at.next)
			if !ok {
				break
			}
			at.lowest = n
			if present && n <= markerNum {
				// The canonical chain answers from here on.
				if row, ok := e.canonicalUpTo(n, markerNum, marker); ok && row != at.next {
					e.noteForkedCommit(e.ch.aboveMarker, n, row)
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
		c := w.list[w.turn]
		n, _, ok := e.ch.chain.HeaderInfo(c.hash)
		if !ok {
			w.turn++
			continue
		}
		if present && n <= markerNum {
			row, ok := e.canonicalUpTo(n, markerNum, marker)
			switch {
			case ok && row == c.hash:
				w.removeAt(w.turn)
				continue
			case ok:
				e.noteForkedCommit(c.hash, n, row)
			}
		} else if e.ch.aboveMarker == (types.Hash{}) {
			// aboveView stays: it is the highest view seen.
			w.removeAt(w.turn)
			e.ch.aboveMarker, e.ch.aboveWalk = c.hash, newLineWalk(c.hash)
			continue
		} else if n >= e.ch.aboveWalk.lowest {
			e.noteForkedCommit(c.hash, n, e.ch.aboveMarker)
		}
		w.turn++
	}
}

// canonicalUpTo is the canonical block at height n, at or below the marker.
func (e *ConsensusEngine) canonicalUpTo(n, markerNum uint64, marker types.Hash) (types.Hash, bool) {
	if n == markerNum {
		return marker, true
	}
	return e.ch.chain.CanonicalHash(n)
}

// noteForkedCommit records a verified commit shown beside the chain of another
// one. It lasts until a restart: which of the two is right is not decided here.
func (e *ConsensusEngine) noteForkedCommit(h types.Hash, num uint64, other types.Hash) {
	if e.ch.forked != (types.Hash{}) {
		return
	}
	e.ch.forked = h
	metricCommittedHeadForked.Inc()
	log.Error("ALARM hotstuff: two verified commits are on different chains; no block gets a vote",
		"committedBlock", h, "committedNumber", num, "other", other)
}

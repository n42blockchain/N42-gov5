// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Verified commits without a header here, of a view not above the one of the marker's
// commit, profile 1 only.
//
// Views rise along a chain, so such a commit is an ancestor of the marker's block, or the
// two chains part below the marker already. It holds no vote. It is kept, its header is
// asked for, and it is compared. Its own header is not needed for that: the headers of the
// marker's chain are followed down, each checked against its hash, to the first one that
// was sealed for a view not above the commit's. That block is the commit, or these are two
// chains and the member halts. Where a header is not here, as below the block of a join,
// the commit is kept and nothing is decided until that header comes.
//
// The comparison runs at the start and in each round of commit_ask.go, never in a vote
// check, and reads at most chMaxWalk headers each time.

package hotstuff

import (
	"fmt"
	"slices"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// maxLateCommits bounds these commits. They have room of their own, so that they never take
// the place of one that holds votes.
const maxLateCommits = 64

// latePass is one way down the marker's chain, for all late commits known when it began.
// A marker that moves on meanwhile stands on top.
type latePass struct {
	top, at types.Hash // at is zero while there is none
	num     uint64     // the height of at
	stopped bool       // the header of at is not here
	said    types.Hash // the block of the last line about that
}

// roomForLate makes room for a late commit: past the bound the one of the lowest view goes that
// was compared as far as the headers reach, or else the one of the lowest view.
func (w *waitingCommits) roomForLate() {
	n, out := 0, -1
	for i, c := range w.list {
		if !c.late {
			continue
		}
		if n++; out < 0 || c.looked && !w.list[out].looked {
			out = i
		}
	}
	if n < maxLateCommits {
		w.lateFull = false
		return
	}
	if !w.lateFull {
		w.lateFull = true
		log.Warn("hotstuff: too many commits of earlier views than the committed head's wait for their header, one of them is no longer compared; none of them holds a vote",
			"block", w.list[out].hash, "view", w.list[out].view, "limit", maxLateCommits)
	}
	w.removeAt(out)
}

// setLate marks the commits without a header here that the marker's commit, of view, has
// passed since they came. Caller must hold e.mu.
func (e *ConsensusEngine) setLate(view ViewNumber) {
	w := &e.ch.waiting
	for i := 0; i < len(w.list); i++ {
		c := w.list[i]
		if c.late || c.placed || c.view > view {
			continue
		}
		if _, _, here := e.headerOrLink(c.hash); here {
			continue
		}
		w.removeAt(i)
		c.late = true
		w.add(c)
		i = -1 // the list changed
	}
}

// compareLateCommits goes on with the pass, or begins one when a commit came since the last.
func (e *ConsensusEngine) compareLateCommits() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lookAtLate()
}

// lookAtLate is compareLateCommits. Caller must hold e.mu.
func (e *ConsensusEngine) lookAtLate() {
	w := &e.ch.waiting
	p := &w.latePass
	views, ok := e.ch.chain.(headerViewReader)
	if !ok || !e.profile1() || e.ch.forked != (types.Hash{}) {
		return
	}
	num, marker, present, err := e.readMarker()
	if err != nil || !present {
		return
	}
	// One whose header came has its height: settleBelowMarker compares it.
	var open []waitingCommit
	fresh := false
	for _, c := range w.list {
		if !c.late {
			continue
		}
		if _, _, here := e.headerOrLink(c.hash); !here {
			open = append(open, c)
			fresh = fresh || !c.looked
		}
	}
	if len(open) == 0 {
		*p = latePass{said: p.said}
		return
	}
	if p.stopped {
		_, _, here := e.boundHeader(p.at)
		p.stopped = !here
	}
	if p.at == (types.Hash{}) || p.stopped {
		if !fresh {
			return
		}
		*p = latePass{top: marker, at: marker, num: num, said: p.said}
		for i := range w.list {
			c := &w.list[i]
			c.looked = c.looked || c.late
		}
		for i := range open {
			open[i].looked = true
		}
	}
	open = slices.DeleteFunc(open, func(c waitingCommit) bool { return !c.looked }) // the next pass is theirs
	for steps := 0; len(open) > 0 && steps <= chMaxWalk; steps++ {
		if i := slices.IndexFunc(open, func(c waitingCommit) bool { return c.hash == p.at }); i >= 0 {
			w.remove(p.at)
			open = slices.Delete(open, i, i+1)
			if len(open) == 0 {
				break
			}
		}
		n, parent, ok := e.boundHeader(p.at)
		if !ok || n != p.num {
			p.stopped = true
			if p.said != p.at {
				p.said = p.at
				log.Warn("hotstuff: a verified commit of an earlier view than the committed head's has no header here, and the headers of the own chain do not reach it; it is kept and holds no vote",
					"view", open[len(open)-1].view, "block", open[len(open)-1].hash, "firstMissing", p.at, "number", p.num)
			}
			return
		}
		view := views.HeaderView(p.at)
		for _, c := range open {
			if n == 0 || view != 0 && view <= c.view {
				e.ch.fork.said = fmt.Sprintf("source: a verified commit is not on the chain of the committed head\ncommit: block %s view %d, its header is not here\n"+
					"committed head: block %s\nits chain has no block between that and number %d, block %s of view %d, that is the commit",
					c.hash.Hex(), uint64(c.view), p.top.Hex(), n, p.at.Hex(), uint64(view))
				e.noteForkedCommit(c.hash, n, p.at, p.top)
				return
			}
		}
		p.at, p.num = parent, n-1
	}
	if len(open) == 0 {
		*p = latePass{said: p.said}
	}
}

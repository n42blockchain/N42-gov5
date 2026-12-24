// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Verified commits without a header here, of a view not above the one of the marker's
// commit, profile 1 only.
//
// The view of a commit is the one of its certificate. The view in a header says nothing
// about it: a block can be proposed again in a later view, so its certificate can be of a
// later view than its header, and of a later one than the header of its child.
//
// Of two verified commits the one of the later view extends the other, or these are two
// chains. So such a commit is an ancestor of the marker's block, or the chains part below
// the marker already. It holds no vote. It is kept, its header is asked for, and it is
// compared, by hash only. Its own header is not needed for that: the headers of the
// marker's chain are followed down, each checked against its hash. The commit is met, or
// they lead to a committed block with a certificate of an earlier view, or to genesis,
// without it: then these are two chains and the member halts. Such certificates are in the
// headers above that block. Where a header is not here, as below the block of a join, the
// commit is kept and nothing is decided until that header comes.
//
// While the view of the marker is not known (marker_view.go), a commit without a header that
// holds the votes is looked for on the same way. Met there it is below the marker and holds
// them no more. Not met it shows nothing, as it may be above the marker.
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
	// named are the CommitQCs in the headers read, by the block still below, the one of the
	// earliest view for each. They are verified when one is used.
	named map[types.Hash]*QuorumCertificate
	// above is the highest commit when the pass began, if it was looked for too.
	above types.Hash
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

// setLate marks the commits without a header here that the marker's commit has passed since
// they came. Where only a later certificate covered the marker, its own one can come after
// that and be of an earlier view than such a commit. The commit is above the marker then and
// holds the votes again. Caller must hold e.mu.
func (e *ConsensusEngine) setLate() {
	w, view := &e.ch.waiting, e.markerCommitView()
	if view == 0 {
		return
	}
	own := e.ch.cover.own != 0
	var moved []waitingCommit
	for _, c := range w.list {
		if c.placed || c.late == (c.view <= view) || c.late && !own {
			continue
		}
		if _, _, here := e.headerOrLink(c.hash); !here {
			moved = append(moved, c)
		}
	}
	for _, c := range moved {
		if _, ok := w.remove(c.hash); ok { // else it made room for one before it
			c.late, c.looked = !c.late, false // it is compared anew
			w.add(c)
		}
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
	if e.ch.chain == nil || !e.profile1() || e.ch.forked != (types.Hash{}) {
		return
	}
	num, marker, present, err := e.readMarker()
	if err != nil || !present {
		return
	}
	// One whose header came has its height: settleBelowMarker compares it.
	var open []waitingCommit
	fresh, unknown := false, e.markerCommitView() == 0
	for _, c := range w.list {
		if !c.late && !unknown {
			continue
		}
		if _, _, here := e.headerOrLink(c.hash); !here {
			open = append(open, c)
			fresh = fresh || !c.looked
		}
	}
	above := types.Hash{}
	if rc := e.ch.aboveMarker; unknown && rc != (types.Hash{}) && rc != marker {
		if _, _, here := e.headerOrLink(rc); !here {
			above = rc
			open = append(open, waitingCommit{hash: rc, view: e.ch.aboveView, looked: rc == p.above})
			fresh = fresh || rc != p.above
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
		*p = latePass{top: marker, at: marker, num: num, said: p.said, above: above}
		for i := range w.list {
			c := &w.list[i]
			c.looked = c.looked || c.late || unknown
		}
		for i := range open {
			open[i].looked = true
		}
	}
	open = slices.DeleteFunc(open, func(c waitingCommit) bool { return !c.looked }) // the next pass is theirs
	for steps := 0; len(open) > 0 && steps <= chMaxWalk; steps++ {
		if i := slices.IndexFunc(open, func(c waitingCommit) bool { return c.hash == p.at }); i >= 0 {
			w.remove(p.at)
			if p.at == e.ch.aboveMarker {
				e.ch.aboveMarker, e.ch.aboveWalk = types.Hash{}, lineWalk{}
			}
			open = slices.Delete(open, i, i+1)
			if len(open) == 0 {
				break
			}
		}
		n, parent, ok := e.boundHeader(p.at)
		if !ok || n != p.num {
			p.stopped = true
			if !ok && unknown && e.ch.gap == (types.Hash{}) {
				e.ch.gap, e.ch.gapNum = p.at, p.num // it is fetched, and the way goes on
			}
			if p.said != p.at && !unknown {
				p.said = p.at
				log.Warn("hotstuff: a verified commit of an earlier view than the committed head's has no header here, and the headers of the own chain do not reach it; it is kept and holds no vote",
					"view", open[len(open)-1].view, "block", open[len(open)-1].hash, "firstMissing", p.at, "number", p.num)
			}
			return
		}
		for _, c := range open {
			if !c.late {
				continue
			}
			if view, ok := e.lateBase(p.at, n, c.view); ok {
				e.ch.fork.said = fmt.Sprintf("source: a verified commit is not on the chain of the committed head\ncommit: block %s view %d, its header is not here\n"+
					"committed head: block %s\nits headers lead down to number %d, block %s, committed in view %d, without the commit",
					c.hash.Hex(), uint64(c.view), p.top.Hex(), n, p.at.Hex(), uint64(view))
				e.noteForkedCommit(c.hash, n, p.at, p.top)
				return
			}
		}
		if n == 0 {
			*p = latePass{said: p.said, above: p.above} // the others are not below the marker
			return
		}
		delete(p.named, p.at)
		p.note(e.headerCommit(p.at))
		p.at, p.num = parent, n-1
	}
	if len(open) == 0 {
		*p = latePass{said: p.said}
	}
}

func (p *latePass) note(qc *QuorumCertificate) {
	if qc == nil {
		return
	}
	old, ok := p.named[qc.BlockHash]
	if ok && old.View <= qc.View || !ok && len(p.named) >= maxNamedBlocks {
		return
	}
	if p.named == nil {
		p.named = make(map[types.Hash]*QuorumCertificate)
	}
	p.named[qc.BlockHash] = qc
}

// lateBase reports whether the block h at height n of the marker's chain is committed with a
// certificate of an earlier view than view, and of which: a commit of view is not below h
// then. Genesis is, in view 0. Caller must hold e.mu.
func (e *ConsensusEngine) lateBase(h types.Hash, n uint64, view ViewNumber) (ViewNumber, bool) {
	if n == 0 {
		return 0, true
	}
	named := e.ch.waiting.latePass.named
	qc := named[h]
	if qc == nil || qc.View >= view {
		return 0, false
	}
	if err := e.checkCommitQCLocked(qc); err != nil {
		delete(named, h)
		return 0, false
	}
	return qc.View, true
}

// headerCommit is the certificate in the stored header of h, nil if there is none. It is not
// verified. Caller must hold e.mu.
func (e *ConsensusEngine) headerCommit(h types.Hash) *QuorumCertificate {
	if c, ok := e.ch.chain.(headerExtraReader); ok {
		return c.HeaderCommit(h)
	}
	return nil
}

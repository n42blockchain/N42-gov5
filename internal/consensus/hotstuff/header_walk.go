// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The walk between two blocks for the committed-head vote rule on profile 1. The
// canonical table answers when it holds both blocks at their heights and the block
// after the lower one is its child. Otherwise the stored headers are walked, at
// most chMaxWalk of them in one call: the place reached is kept for a few lower
// ends, and the next check goes on from there. So the engine mutex is held for a
// bounded time, and a long gap takes several checks.
//
// A block below a commit is compared by the headers alone (belowOnChain).

package hotstuff

import "github.com/n42blockchain/N42/common/types"

const (
	// walkNear is the length up to which a walk is neither kept nor looked up in
	// the canonical table: the usual vote is a few links above the commit.
	walkNear = 16
	// walkCanonicalEvery is how often a longer walk asks the canonical table.
	walkCanonicalEvery = 256
	// maxHeaderWalks bounds the walks kept, one for each lower end.
	maxHeaderWalks = 4
)

// headerWalk is a walk already made: known links lead from top down to at, whose
// height is num.
type headerWalk struct {
	top, at types.Hash
	num     uint64
}

// walkEnd says how a walk ended.
type walkEnd int

const (
	walkDone   walkEnd = iota // the height is reached
	walkGap                   // a header is missing
	walkPaused                // more steps are needed than one call makes
)

// ancestorAt returns the ancestor of block h (height num) at height target, where
// the caller expects low. known is false while a header is missing or more steps
// are needed than one call makes. Caller must hold e.mu.
func (e *ConsensusEngine) ancestorAt(h types.Hash, num uint64, low types.Hash, target uint64) (at types.Hash, known bool) {
	at, _, end := e.walkDown(h, num, low, target, true)
	return at, end == walkDone
}

// belowOnChain compares block low at height n with the chain of c at height cNum,
// above n. The headers decide. Canonical rows can be left from another chain: where a
// header is missing, one that names low allows it, and one that names another block
// shows nothing. Below the marker that header is to be fetched then (gap). other is
// the block on c's chain, if it is not low. Caller must hold e.mu.
func (e *ConsensusEngine) belowOnChain(low types.Hash, n uint64, c types.Hash, cNum uint64) (v headVerdict, other types.Hash) {
	at, atNum, end := e.walkDown(c, cNum, low, n, false)
	if end == walkGap {
		if row, ok := e.ch.chain.CanonicalHash(n); ok && row == low && (c == e.canonicalHeadHash() || e.canonicalAt(c, cNum)) {
			return headAllow, types.Hash{}
		} else if ok && row != low && c == e.canonicalHeadHash() {
			e.ch.gap, e.ch.gapNum = at, atNum
		}
	}
	switch {
	case end != walkDone:
		return headWait, types.Hash{}
	case at != low:
		return headRefuse, at
	}
	return headAllow, types.Hash{}
}

// walkDown is the walk of ancestorAt. With rows the canonical table ends it early
// when it holds both blocks. After a gap at is the block whose header is missing,
// at height atNum.
func (e *ConsensusEngine) walkDown(h types.Hash, num uint64, low types.Hash, target uint64, rows bool) (at types.Hash, atNum uint64, end walkEnd) {
	w, kept := e.ch.walks[low]
	var near types.Hash // the block walkNear links below h: later blocks share it
	joined := false
	keep := func() {
		// The top moves up only once blocks are far above it.
		if joined && near == (types.Hash{}) {
			e.keepHeaderWalk(low, headerWalk{top: w.top, at: h, num: num})
		} else if near != (types.Hash{}) {
			e.keepHeaderWalk(low, headerWalk{top: near, at: h, num: num})
		}
	}
	for steps := 0; num > target; steps++ {
		if kept && !joined && h == w.top && w.num <= num {
			h, num, joined = w.at, w.num, true
			continue
		}
		if steps == walkNear && !joined {
			near = h
		}
		if rows && (steps == walkNear || steps > 0 && steps%walkCanonicalEvery == 0) {
			if e.canonicalAt(low, target) && e.canonicalAt(h, num) && e.canonicalChild(low, target) {
				return low, target, walkDone
			}
		}
		if steps >= chMaxWalk {
			keep()
			return types.Hash{}, num, walkPaused
		}
		p, ok := e.parentForWalk(h)
		if !ok {
			keep()
			return h, num, walkGap
		}
		h, num = p, num-1
	}
	keep()
	return h, num, walkDone
}

func (e *ConsensusEngine) keepHeaderWalk(low types.Hash, w headerWalk) {
	if _, ok := e.ch.walks[low]; !ok && len(e.ch.walks) >= maxHeaderWalks {
		clear(e.ch.walks)
	}
	if e.ch.walks == nil {
		e.ch.walks = make(map[types.Hash]headerWalk, maxHeaderWalks)
	}
	e.ch.walks[low] = w
}

// canonicalAt reports whether the canonical table holds h at height num.
func (e *ConsensusEngine) canonicalAt(h types.Hash, num uint64) bool {
	c, ok := e.ch.chain.CanonicalHash(num)
	return ok && c == h
}

// canonicalChild reports whether the canonical block after height num is a child of
// h. Rows above a commit that branch off below it are not.
func (e *ConsensusEngine) canonicalChild(h types.Hash, num uint64) bool {
	next, ok := e.ch.chain.CanonicalHash(num + 1)
	if !ok {
		return false
	}
	_, parent, ok := e.ch.chain.HeaderInfo(next)
	return ok && parent == h
}

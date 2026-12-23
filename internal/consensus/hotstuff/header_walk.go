// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The walk between two blocks for the committed-head vote rule on profile 1. It
// always ends. The canonical table answers when it holds both blocks at their
// heights. Otherwise the stored headers are walked, at most chMaxWalk of them in
// one call: the place reached is kept, and the next check goes on from there. So
// the engine mutex is held for a bounded time, and a long gap takes several
// checks instead of holding the vote for good.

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

// ancestorAt returns the ancestor of block h (height num) at height target, where
// the caller expects low. known is false while a header is missing or more steps
// are needed than one call makes. Caller must hold e.mu.
func (e *ConsensusEngine) ancestorAt(h types.Hash, num uint64, low types.Hash, target uint64) (at types.Hash, known bool) {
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
		if steps == walkNear || steps > 0 && steps%walkCanonicalEvery == 0 {
			if e.canonicalAt(low, target) && e.canonicalAt(h, num) {
				return low, true
			}
		}
		if steps >= chMaxWalk {
			keep()
			return types.Hash{}, false
		}
		p, ok := e.headParentOrStored(h)
		if !ok {
			keep()
			return types.Hash{}, false
		}
		h, num = p, num-1
	}
	keep()
	return h, true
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

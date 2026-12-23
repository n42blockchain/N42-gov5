// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Sharded fold. After the sharded apply the twigs to fold are known without a
// list of leaves: the batch's new slots are one contiguous range, so in every
// twig they are one run of leaves, and one run of parents on every level
// above. A twig is an independent subtree, so each goroutine takes whole
// twigs: the live bits of the new slots, the leaf tree over them and the
// twig's committed root. Twigs that only lost entries need the last step.
//
// The nodes hashed, and their values, are those of foldTouched: the union of
// the paths above the new leaves. The upper tree is left to Root.

package qmdb

import (
	"os"
	"strconv"
	"sync"
	"sync/atomic"
)

// ShardFoldWorkers is the number of goroutines the sharded apply folds the
// batch's twigs on (N42_QMDB_SHARD_FOLD; 0, the default, keeps the serial
// fold). Read once at init; tests set it directly.
var ShardFoldWorkers = func() int {
	n, err := strconv.Atoi(os.Getenv("N42_QMDB_SHARD_FOLD"))
	if err != nil || n < 0 {
		return 0
	}
	return min(n, 64)
}()

// foldSharded makes the slots [base, end) live and folds every twig the
// batch touched. The leaves are written, and nothing else waits to be folded
// (canFoldSharded).
func (t *Tree) foldSharded(base, end uint64, workers int) {
	first, last := int(base/TwigSize), int(base/TwigSize)-1 // no new slots
	if end > base {
		last = int((end - 1) / TwigSize)
	}
	ids := make([]int, 0, last-first+1+len(t.bitsTouched))
	for id := first; id <= last; id++ {
		tw := t.twigs[id]
		tw.metaDirty = true
		t.noteTwig(tw, id)
		t.markUpperDirty(id)
		ids = append(ids, id)
	}
	for id := range t.bitsTouched {
		if id < first || id > last {
			ids = append(ids, id)
		}
	}
	var next atomic.Int64
	run := func() {
		for {
			i := int(next.Add(1)) - 1
			if i >= len(ids) {
				return
			}
			id := ids[i]
			tw := t.twigs[id]
			if id >= first && id <= last {
				from := max(base, uint64(id)*TwigSize) - uint64(id)*TwigSize
				to := min(end, uint64(id+1)*TwigSize) - uint64(id)*TwigSize
				tw.live += int(to - from)
				for l := from; l < to; l++ {
					tw.setBit(l, true)
				}
				tw.foldRun(int(from), int(to))
			}
			if !tw.dirty {
				tw.refreshBitsRoot()
			}
		}
	}
	var wg sync.WaitGroup
	for w := 1; w < min(workers, len(ids)); w++ {
		wg.Add(1)
		go func() { defer wg.Done(); run() }()
	}
	run()
	wg.Wait()
	clear(t.bitsTouched)
}

// canFoldSharded reports whether the batch about to start is all there will
// be to fold. Leaves an open batch left behind belong to foldTouched.
func (t *Tree) canFoldSharded() bool {
	return len(t.batchTouched) == 0 && len(t.leafJobs) == 0
}

// foldRun rehashes the nodes above leaves [from, to), from < to.
func (tw *twig) foldRun(from, to int) {
	lo, hi := (TwigSize+from)/2, (TwigSize+to-1)/2
	for ; lo >= 1; lo, hi = lo/2, hi/2 {
		hashNodesRun(tw.nodes[:], lo, hi-lo+1)
	}
	tw.leafRoot = tw.nodes[1]
}

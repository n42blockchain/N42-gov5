// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The sharded apply's entry window. The window holds the entries of the last
// few blocks (EvictLag). As a plain slice it is allocated and copied by one
// goroutine every block or two: once when a block no longer fits behind it,
// once when the eviction trims it. At 313k entries of 64 bytes a block that
// is 80 MB copied into fresh memory, longer than the hashing.
//
// With the switch on, the window slides through one buffer with twice the
// room it needs. At the buffer's end the resident entries move back to its
// start, copied by several goroutines, and nothing is allocated. The price is
// the buffer: twice the largest window, as long as the tree lives.

package qmdb

import (
	"os"
	"strconv"
	"sync"
)

// ShardWindowWorkers is the number of goroutines that move the entry window
// when the sharded apply grows it (N42_QMDB_SHARD_WINDOW; 0, the default,
// keeps the plain slice). Read once at init; tests set it directly.
var ShardWindowWorkers = func() int {
	n, err := strconv.Atoi(os.Getenv("N42_QMDB_SHARD_WINDOW"))
	if err != nil || n < 0 {
		return 0
	}
	return min(n, 64)
}()

// slideWindow gives the entry window room for need entries, need > len. The
// caller writes the new ones. Entries are only ever handed out as copies, so
// nobody else looks at the buffer.
func (t *Tree) slideWindow(need, workers int) {
	old := t.entries
	if need <= cap(old) {
		t.entries = old[:need]
		return
	}
	buf := t.winBuf[:cap(t.winBuf)]
	switch {
	case len(buf) < need || len(buf)/8 > need: // too small, or left by a far larger window
		buf = nil
	case t.windowInBuf() && len(buf)-cap(old) < len(old): // the two places overlap
		buf = nil
	}
	if buf == nil {
		buf = make([]entry, 2*need)
		t.winBuf = buf
	}
	workers = max(1, min(workers, len(old)/shardApplyMinChunk))
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			copy(buf[lo:hi], old[lo:hi])
			clear(old[lo:hi]) // let the values go
		}(w*len(old)/workers, (w+1)*len(old)/workers)
	}
	wg.Wait()
	t.entries = buf[:need]
}

// windowInBuf reports whether the entry window is a part of winBuf: slices of
// one array that both reach its end.
func (t *Tree) windowInBuf() bool {
	b, e := cap(t.winBuf), cap(t.entries)
	return b > 0 && e > 0 && &t.winBuf[:b][b-1] == &t.entries[:e][e-1]
}

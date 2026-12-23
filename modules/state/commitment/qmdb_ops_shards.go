// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"encoding/binary"
	"os"
	"slices"
	"strconv"
	"sync"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/qmdb"
)

// EnvRootOpsWorkers is the number of goroutines that build and sort a
// block's ops (default 0: buildAccountOps' at most eight, and a sort on one).
const EnvRootOpsWorkers = "N42_ROOT_OPS_WORKERS"

var rootOpsWorkers = parseRootOpsWorkers(os.Getenv(EnvRootOpsWorkers))

func parseRootOpsWorkers(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 2 {
		return 0
	}
	return min(n, 64)
}

// SetRootOpsWorkersForTest sets the worker count and returns the restore.
func SetRootOpsWorkersForTest(n int) func() {
	prev := rootOpsWorkers
	rootOpsWorkers = n
	return func() { rootOpsWorkers = prev }
}

// buildOpsSharded returns buildRootOpsToday's ops, built and sorted by
// workers goroutines: each hashes and encodes a part of the accounts and
// counts its ops by the first key byte, the counts give every part its place
// in each of the 256 buckets, and the buckets are sorted one by one. A key
// occurs once, so there is only one sorted list.
func buildOpsSharded(accounts map[types.Address]*account.StateAccount,
	storage map[types.Address]map[types.Hash]*uint256.Int, workers int) []qmdb.Op {
	type entry struct {
		addr types.Address
		acct *account.StateAccount
	}
	es := make([]entry, 0, len(accounts))
	for addr, acct := range accounts {
		es = append(es, entry{addr, acct})
	}
	parts := make([][]qmdb.Op, workers+1)
	parts[workers] = appendStorageOps(nil, storage)
	counts := make([][257]int, workers+1)
	each := func(n int, fn func(i int)) {
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) { defer wg.Done(); fn(i) }(i)
		}
		wg.Wait()
	}
	each(workers+1, func(w int) {
		if w < workers {
			mine := es[w*len(es)/workers : (w+1)*len(es)/workers]
			ops := make([]qmdb.Op, len(mine))
			for i, e := range mine {
				ops[i] = accountOp(e.addr, e.acct)
			}
			parts[w] = ops
		}
		for i := range parts[w] {
			counts[w][parts[w][i].KeyHash[0]]++
		}
	})
	var start [257]int
	at := 0
	for b := 0; b < 256; b++ {
		start[b] = at
		for w := range counts {
			n := counts[w][b]
			counts[w][b] = at
			at += n
		}
	}
	start[256] = at
	out := make([]qmdb.Op, at)
	each(workers+1, func(w int) {
		pos := &counts[w]
		for _, op := range parts[w] {
			b := op.KeyHash[0]
			out[pos[b]] = op
			pos[b]++
		}
	})
	each(workers, func(w int) {
		var s opsBucketScratch
		for b := w; b < 256; b += workers {
			s.sort(out[start[b]:start[b+1]])
		}
	})
	return out
}

// opsBucketScratch sorts one bucket of ops, which share their first byte.
type opsBucketScratch struct {
	idx []opsBucketKey
	tmp []qmdb.Op
}

type opsBucketKey struct {
	key uint64
	i   int32
}

// sort orders the bucket by its keys' first eight bytes on small elements
// and moves each op once; equal prefixes fall back to the whole key.
func (s *opsBucketScratch) sort(ops []qmdb.Op) {
	if len(ops) < 2 {
		return
	}
	s.idx = s.idx[:0]
	for i := range ops {
		s.idx = append(s.idx, opsBucketKey{binary.BigEndian.Uint64(ops[i].KeyHash[:8]), int32(i)})
	}
	slices.SortFunc(s.idx, func(a, b opsBucketKey) int {
		switch {
		case a.key < b.key:
			return -1
		case a.key > b.key:
			return 1
		}
		return compareOps(ops[a.i], ops[b.i])
	})
	s.tmp = append(s.tmp[:0], ops...)
	for i, k := range s.idx {
		ops[i] = s.tmp[k.i]
	}
}

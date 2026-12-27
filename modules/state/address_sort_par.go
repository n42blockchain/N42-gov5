// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// sortAddresses over several goroutines (N42_HOIST_SORT_WORKERS). The list is
// spread by its first byte in chunks, one goroutine each, then every first-byte
// group is spread by its second byte and finished on its own. Equal addresses
// can't be told apart, so the result is the one sorted list.

package state

import (
	"slices"
	"sync"
	"sync/atomic"

	"github.com/n42blockchain/N42/common/types"
)

var addrParPool = sync.Pool{New: func() any { return new([]types.Address) }}

// sortAddressesParallel sorts addrs as sortAddresses does, on up to workers
// goroutines.
func sortAddressesParallel(addrs []types.Address, workers int) {
	n := len(addrs)
	if workers < 2 || n < 2*radixSortMin {
		sortAddresses(addrs)
		return
	}
	buf := addrParPool.Get().(*[]types.Address)
	defer addrParPool.Put(buf)
	if cap(*buf) < n {
		*buf = make([]types.Address, n)
	}
	out := (*buf)[:n]

	per := (n + workers - 1) / workers
	chunks := (n + per - 1) / per
	pos := make([][256]int, chunks) // by chunk: where its next address of a byte goes
	parallel := func(f func(c int)) {
		var wg sync.WaitGroup
		for c := 0; c < chunks; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f(c)
			}()
		}
		wg.Wait()
	}
	parallel(func(c int) {
		var cnt [256]int
		for i := c * per; i < min((c+1)*per, n); i++ {
			cnt[addrs[i][0]]++
		}
		pos[c] = cnt
	})
	var start [257]int
	sum := 0
	for b := 0; b < 256; b++ {
		start[b] = sum
		for c := range pos {
			k := pos[c][b]
			pos[c][b] = sum
			sum += k
		}
	}
	start[256] = sum
	parallel(func(c int) {
		p := pos[c]
		for i := c * per; i < min((c+1)*per, n); i++ {
			b := addrs[i][0]
			out[p[b]] = addrs[i]
			p[b]++
		}
	})
	var next atomic.Int32
	parallel(func(int) {
		for {
			b := int(next.Add(1)) - 1
			if b >= 256 {
				return
			}
			sortAddressGroup(out[start[b]:start[b+1]], addrs[start[b]:start[b+1]])
		}
	})
}

// sortAddressGroup sorts src, addresses with one first byte, into dst.
func sortAddressGroup(src, dst []types.Address) {
	var cnt, pos [257]int
	for i := range src {
		cnt[int(src[i][1])+1]++
	}
	for i := 1; i < len(cnt); i++ {
		cnt[i] += cnt[i-1]
	}
	pos = cnt
	for i := range src {
		b := src[i][1]
		dst[pos[b]] = src[i]
		pos[b]++
	}
	for b := 0; b < 256; b++ {
		bucket := dst[cnt[b]:cnt[b+1]]
		if len(bucket) > radixBucketMax {
			slices.SortFunc(bucket, compareAddresses)
			continue
		}
		for i := 1; i < len(bucket); i++ {
			for j := i; j > 0 && compareAddresses(bucket[j-1], bucket[j]) > 0; j-- {
				bucket[j-1], bucket[j] = bucket[j], bucket[j-1]
			}
		}
	}
}

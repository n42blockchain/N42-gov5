// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"testing"
	"time"
)

// BenchmarkCaptureSizes is one capture into a row buffer, entries packed, by
// block size and worker count: its time (median of the captures) and the
// memory the buffer holds until it is dropped. "new" appends all keys to an
// empty tree, "replaced" gives keys on disk a new value, so that as many old
// slots die.
func BenchmarkCaptureSizes(b *testing.B) {
	defer SetEntryPackForTest(true)()
	for _, replaced := range []bool{false, true} {
		for _, n := range []int{1100, 8200, 60_000, 313_000} {
			for _, workers := range []int{0, 4, 8} {
				b.Run(fmt.Sprintf("replaced=%v/n=%d/workers=%d", replaced, n, workers), func(b *testing.B) {
					ops := make([]Op, n)
					rng := rand.New(rand.NewSource(1))
					for i := range ops {
						rng.Read(ops[i].KeyHash[:])
						ops[i].Value = make([]byte, 12)
					}
					slices.SortFunc(ops, func(x, y Op) int { return slices.Compare(x.KeyHash[:], y.KeyHash[:]) })
					var took []time.Duration
					var held, alloc float64
					for i := 0; i < b.N; i++ {
						s := &captureSide{workers: workers, tr: New(), store: newMapStore(), lag: EvictLag{K: 2}}
						s.wire()
						s.tr.ApplyOps(ops)
						s.tr.Root()
						if replaced {
							s.tr.ApplyOps(ops) // a first flush, without its rows
							s.tr.Root()
							s.through, s.tr.flushedThrough = uint64(n), uint64(n)
							s.tr.deadFlushed = s.tr.deadFlushed[:0]
							for j := 0; j < n; j++ {
								s.tr.deadFlushed = append(s.tr.deadFlushed, uint64(j))
							}
							for _, tw := range s.tr.twigs {
								tw.blobOnDisk = true
							}
						}
						s.tr.stagedDead = make([]uint64, 0, n)
						var m0, m1, m2 runtime.MemStats
						runtime.GC()
						runtime.ReadMemStats(&m0)
						t0 := time.Now()
						buf, _, _, err := s.flush(0)
						took = append(took, time.Since(t0))
						if err != nil {
							b.Fatal(err)
						}
						runtime.ReadMemStats(&m1)
						runtime.GC()
						runtime.ReadMemStats(&m2)
						alloc += float64(m1.TotalAlloc-m0.TotalAlloc) / 1e6
						held += float64(int64(m2.HeapAlloc)-int64(m0.HeapAlloc)) / 1e6
						runtime.KeepAlive(buf)
						runtime.KeepAlive(s)
					}
					slices.Sort(took)
					b.ReportMetric(0, "ns/op")
					b.ReportMetric(float64(took[len(took)/2].Nanoseconds())/1e6, "capture-ms")
					b.ReportMetric(held/float64(b.N), "held-MB")
					b.ReportMetric(alloc/float64(b.N), "alloc-MB")
				})
			}
		}
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package layered

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// vmRSSBytes returns the process resident set size from /proc, or 0 when
// /proc is unavailable.
func vmRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return kb * 1024
	}
	return 0
}

// TestShardedCache_EmptyDefaultFootprint guards against eager map
// preallocation: an empty cache built with the default geometry
// (256 shards x 512K entries) must not reserve memory proportional to its
// capacity. Preallocating capacity/4 slots per shard used to cost ~3 GB
// before a single entry was stored.
func TestShardedCache_EmptyDefaultFootprint(t *testing.T) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	rssBefore := vmRSSBytes()

	c := NewShardedCache(DefaultCacheShards, DefaultCacheCapacity)

	runtime.GC()
	runtime.ReadMemStats(&after)
	rssAfter := vmRSSBytes()
	runtime.KeepAlive(c)

	heap := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	rss := int64(rssAfter) - int64(rssBefore)
	t.Logf("empty default cache: heap +%.1f MiB, RSS +%.1f MiB",
		float64(heap)/(1<<20), float64(rss)/(1<<20))

	const limit = 16 << 20
	if heap > limit {
		t.Fatalf("empty default cache holds %d bytes of heap, want <= %d", heap, limit)
	}
}

// BenchmarkCachePutDistinct inserts distinct keys so that shard maps grow
// from empty; it measures the cost of on-demand map growth on the put path.
func BenchmarkCachePutDistinct(b *testing.B) {
	keys := make([][]byte, 1<<20)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("addr-%08d", i))
	}
	val := []byte("balance-999")
	c := NewShardedCache(256, 100000)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i&(len(keys)-1) == 0 && i > 0 {
			b.StopTimer()
			c = NewShardedCache(256, 100000)
			b.StartTimer()
		}
		c.Put("Account", keys[i&(len(keys)-1)], val)
	}
}

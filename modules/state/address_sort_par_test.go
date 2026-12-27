// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// The parallel sort gives the serial sort's list, repeats included: random
// lists, lists with many equal addresses, lists crowded into one first byte or
// one 16-bit prefix, sorted and reversed ones, for sizes around the threshold
// and worker counts that don't divide them.
func TestSortAddressesParallelMatchesSerial(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	shapes := map[string]func(a []types.Address){
		"random": func([]types.Address) {},
		"half repeats": func(a []types.Address) {
			for i := range a {
				if i%2 == 1 {
					a[i] = a[r.Intn(i)]
				}
			}
		},
		"few distinct": func(a []types.Address) {
			for i := 50; i < len(a); i++ {
				a[i] = a[r.Intn(50)]
			}
		},
		"one first byte": func(a []types.Address) {
			for i := range a {
				a[i][0] = 0xAB
			}
		},
		"one prefix": func(a []types.Address) {
			for i := range a {
				a[i][0], a[i][1] = 0xFF, 0xFF
			}
		},
		"all equal": func(a []types.Address) {
			for i := range a {
				a[i] = a[0]
			}
		},
		"sorted":   func(a []types.Address) { slices.SortFunc(a, compareAddresses) },
		"reversed": func(a []types.Address) { slices.SortFunc(a, compareAddresses); slices.Reverse(a) },
	}
	for name, shape := range shapes {
		for _, n := range []int{1, 2*radixSortMin - 1, 2 * radixSortMin, 2*radixSortMin + 1, 60001} {
			src := make([]types.Address, n)
			for i := range src {
				r.Read(src[i][:])
			}
			shape(src)
			want := slices.Clone(src)
			sortAddresses(want)
			for _, w := range []int{1, 2, 7, 16, 61} {
				got := slices.Clone(src)
				sortAddressesParallel(got, w)
				if !slices.Equal(got, want) {
					t.Fatalf("%s n=%d workers=%d: not the serial sort's list", name, n, w)
				}
			}
			// Control: a list short of one repeat must not pass for the same.
			if name == "half repeats" && n > 2 {
				bad := slices.Clone(want)
				for i := 1; i < len(bad); i++ {
					if bad[i] == bad[i-1] {
						bad = slices.Delete(bad, i, i+1)
						break
					}
				}
				if slices.Equal(bad, want) {
					t.Fatal("control: a dropped repeat went unseen")
				}
			}
		}
	}
}

// The block's results with the parallel sort and more look-up goroutines are
// those of the serial path, and so are the prepared write's rows.
func TestFinalizeHoistWorkersMatch(t *testing.T) {
	defer SetHoistSortWorkersForTest(7)()
	defer SetHoistLookupWorkersForTest(13)()
	if n := hoistWorkers(1 << 20); runtime.GOMAXPROCS(0) >= 13 && n != 13 {
		t.Fatalf("look-up goroutines %d, want 13", n)
	}
	TestFinalizeHoistMatchesSerial(t)
	TestShortPrepMatches(t)
	TestShortPrepOldWay(t)
}

// Unset, the hoist keeps today's limit.
func TestHoistWorkersDefault(t *testing.T) {
	if hoistSortWorkers != 0 || hoistLookupWorkers != 0 {
		t.Skip("set in the environment")
	}
	if n := hoistWorkers(1 << 20); n > finalizeWorkerCap() {
		t.Fatalf("look-up goroutines %d, want at most %d", n, finalizeWorkerCap())
	}
	for v, want := range map[string]int{"": 0, "x": 0, "-3": 0, "1": 0, "16": 16, "999": 64} {
		if got := parseHoistWorkers(v); got != want {
			t.Fatalf("parseHoistWorkers(%q) = %d, want %d", v, got, want)
		}
	}
}

// BenchmarkHoistParts prints the hoist's steps at a full block's size, old
// values kept (N42_PREP_FROM_HOIST).
func BenchmarkHoistParts(b *testing.B) {
	defer SetFinalizeFastForTest(true)()
	defer SetFinalizeHoistForTest(true)()
	const n = 278000
	known := bulkKnown{}
	addrs := make([]types.Address, n)
	for i := range addrs {
		a := testAddr("hoist-parts", i)
		acc := account.NewAccount()
		acc.Balance.SetUint64(uint64(1000 + i))
		known[a] = &acc
		addrs[i] = a
	}
	for _, keep := range []bool{false, true} {
		for _, w := range [][2]int{{0, 0}, {16, 0}, {16, 32}} {
			b.Run(fmt.Sprintf("keep=%v/sort=%d/lookup=%d/procs=%d", keep, w[0], w[1], runtime.GOMAXPROCS(0)), func(b *testing.B) {
				defer SetHoistSortWorkersForTest(w[0])()
				defer SetHoistLookupWorkersForTest(w[1])()
				var sum HoistParts
				for i := 0; i < b.N; i++ {
					h := &detachHoist{keep: keep, done: make(chan struct{}), armAt: time.Now()}
					b.StopTimer()
					l := slices.Clone(addrs)
					rand.Shuffle(n, func(x, y int) { l[x], l[y] = l[y], l[x] })
					b.StartTimer()
					h.run(l, nil, known)
					p := h.parts
					sum.Sort += p.Sort
					sum.Dedupe += p.Dedupe
					sum.Alloc += p.Alloc
					sum.Lookup += p.Lookup
					sum.LastStart += p.LastStart
				}
				rep := func(v int64, u string) { b.ReportMetric(float64(v)/float64(b.N)/1e6, u) }
				rep(int64(sum.Sort), "ms-sort")
				rep(int64(sum.Dedupe), "ms-dedupe")
				rep(int64(sum.Alloc), "ms-alloc")
				rep(int64(sum.Lookup), "ms-lookup")
				rep(int64(sum.LastStart), "ms-laststart")
			})
		}
	}
}

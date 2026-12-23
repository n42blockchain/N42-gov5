// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/qmdb"
)

// BenchmarkRootLineG times the state root of a block that changes every
// account of a genesis allocation (N42_BENCH_ALLOC, a JSON object of address
// -> {balance}): all of them, and the first tenth. Balance 1 marks a
// receiver, everything else is a sender and also gets a new nonce. All
// accounts are in the tree beforehand; the tree is in memory, nothing is
// flushed. Reported: ms a block from the dirty map to the root, its parts,
// and ns per account.
//
//	N42_BENCH_ALLOC=/data/n42-build/perf/line-g/alloc-line-g.json \
//	  go test -tags nosqlite,noboltdb -run NONE -bench BenchmarkRootLineG -benchtime 20x ./modules/state/commitment/
func BenchmarkRootLineG(b *testing.B) {
	path := os.Getenv("N42_BENCH_ALLOC")
	if path == "" {
		b.Skip("N42_BENCH_ALLOC names the allocation")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	var alloc map[string]struct{ Balance string }
	if err := json.Unmarshal(raw, &alloc); err != nil {
		b.Fatal(err)
	}
	type acct struct {
		addr   types.Address
		sender bool
	}
	all := make([]acct, 0, len(alloc))
	for a, v := range alloc {
		all = append(all, acct{types.HexToAddress(a), v.Balance != "0x1"})
	}
	sort.Slice(all, func(i, j int) bool { return string(all[i].addr[:]) < string(all[j].addr[:]) })
	block := func(accts []acct, r int) map[types.Address]*account.StateAccount {
		m := make(map[types.Address]*account.StateAccount, len(accts))
		for i, a := range accts {
			s := &account.StateAccount{Initialised: true, CodeHash: emptyCodeHashForTest}
			if a.sender {
				s.Nonce = uint64(41 * r)
				s.Balance.SetUint64(1e18 - uint64(r)*1e12)
			} else {
				s.Balance.SetUint64(1e15 + uint64(r)*uint64(i+1))
			}
			m[a.addr] = s
		}
		return m
	}
	for _, n := range []int{len(all) / 10, len(all)} {
		for _, workers := range []int{1, 8, 16, 32} {
			b.Run(fmt.Sprintf("accounts=%d/shards=%d", n, workers), func(b *testing.B) {
				prevW := qmdb.ShardApplyWorkers
				qmdb.ShardApplyWorkers = workers
				defer func() { qmdb.ShardApplyWorkers = prevW }()
				defer SetRootOpsFromRunForTest("off")()
				defer SetRootOpsUnlockedForTest("on")()
				accts := all[:n]
				rc := NewQMDBRootComputer()
				rc.t.SetIndex(qmdb.NewIndexFor(rc.t, 1<<20))
				if _, err := rc.ComputeRoot(block(accts, 0), nil); err != nil {
					b.Fatal(err)
				}
				var total, pre, apply time.Duration
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					m := block(accts, i+1)
					h := NewAccountOpsHint()
					h.MarkBuilt()
					b.StartTimer()
					t0 := time.Now()
					if _, err := rc.ComputeRootHinted(m, nil, h); err != nil {
						b.Fatal(err)
					}
					total += time.Since(t0)
					p := LastComputeRootPhases()
					pre += p.PreOps + p.Collect
					apply += p.Apply
				}
				b.StopTimer()
				ms := func(d time.Duration) float64 { return float64(d.Nanoseconds()) / float64(b.N) / 1e6 }
				b.ReportMetric(ms(total), "root-ms/block")
				b.ReportMetric(ms(pre), "ops-ms/block")
				b.ReportMetric(ms(apply), "apply-ms/block")
				b.ReportMetric(ms(total)*1e6/float64(n), "ns/account")
			})
		}
	}
}

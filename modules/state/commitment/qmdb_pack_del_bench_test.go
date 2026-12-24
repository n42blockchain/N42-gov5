// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
)

// BenchmarkPackDeleteReplay times the writer's replay of a captured block of
// line G into a store on disk (a directory made in N42_BENCH_DIR), with the
// pack deletes as captured and with the repeats left out here. Both replays
// of a block start from the same store: each runs in a transaction of its own
// that is rolled back, in turns first and second, and a third one commits.
// With N42_QMDB_PACK_DEL_ONCE=1 the capture has no repeats and both are equal.
func BenchmarkPackDeleteReplay(b *testing.B) {
	path, base := os.Getenv("N42_BENCH_ALLOC"), os.Getenv("N42_BENCH_DIR")
	if path == "" || base == "" || !qmdb.EntryPackOn() {
		b.Skip("needs N42_BENCH_ALLOC, N42_BENCH_DIR and N42_QMDB_ENTRY_PACK=1")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	var alloc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &alloc); err != nil {
		b.Fatal(err)
	}
	all := make([]types.Address, 0, len(alloc))
	for a := range alloc {
		all = append(all, types.HexToAddress(a))
	}
	slices.SortFunc(all, func(x, y types.Address) int { return slices.Compare(x[:], y[:]) })
	block := func(r, share int) map[types.Address]*account.StateAccount {
		m := make(map[types.Address]*account.StateAccount, len(all))
		x := uint64(r)*0x9e3779b97f4a7c15 + 1
		for _, a := range all {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			if r > 0 && int(x%100) >= share {
				continue
			}
			s := &account.StateAccount{Initialised: true, CodeHash: emptyCodeHashForTest, Nonce: uint64(41 * r)}
			s.Balance.SetUint64(1e18 - uint64(r)*1e12)
			m[a] = s
		}
		return m
	}
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	defer func() { kv.ChaindataTablesCfg = prevCfg }()
	for _, share := range []int{91, 96, 100} {
		b.Run(fmt.Sprintf("share=%d", share), func(b *testing.B) {
			dir, err := os.MkdirTemp(base, "packdel-")
			if err != nil {
				b.Fatal(err)
			}
			defer os.RemoveAll(dir)
			db, err := mdbx.NewMDBX(log.New()).Path(dir).MapSize(64 * datasize.GB).
				WithTableCfg(func(kv.TableCfg) kv.TableCfg { return modules.N42TableCfg }).
				WriteMergeThreshold(4 * 8192).Open(b.Context())
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			rc := NewQMDBRootComputer()
			rc.t.SetIndex(qmdb.NewIndexFor(rc.t, 1<<20))
			rc.SetEvictLag(4)
			replay := func(buf *captureRows, commit bool) time.Duration {
				tx, err := db.BeginRw(b.Context())
				if err != nil {
					b.Fatal(err)
				}
				defer tx.Rollback()
				t0 := time.Now()
				if err := buf.replay(tx); err != nil {
					b.Fatal(err)
				}
				d := time.Since(t0)
				if commit {
					if err := tx.Commit(); err != nil {
						b.Fatal(err)
					}
				}
				return d
			}
			const warm = 6
			var whole, once, capture time.Duration
			var dels, repeats int
			for i := 0; i < warm+b.N; i++ {
				ro, err := db.BeginRo(b.Context())
				if err != nil {
					b.Fatal(err)
				}
				rc.SetCold(ro)
				if _, err := rc.ComputeRoot(block(i, share), nil); err != nil {
					b.Fatal(err)
				}
				buf := &captureRows{}
				c := rc.StartFlushToFrom(buf, true, ro, ro.Rollback)
				if _, err := c.Wait(); err != nil {
					b.Fatal(err)
				}
				if i >= warm {
					capture += c.Took()
					less, seen := &captureRows{}, map[string]bool{}
					for _, r := range buf.rows {
						if r.Del {
							dels++
							if seen[string(r.Key)] {
								repeats++
								continue
							}
							seen[string(r.Key)] = true
						}
						less.rows = append(less.rows, r)
					}
					if i%2 == 0 {
						whole += replay(buf, false)
						once += replay(less, false)
					} else {
						once += replay(less, false)
						whole += replay(buf, false)
					}
				}
				replay(buf, true)
				rc.CommitFlushed()
			}
			ms := func(d time.Duration) float64 { return float64(d.Nanoseconds()) / float64(b.N) / 1e6 }
			b.ReportMetric(ms(capture), "capture-ms")
			b.ReportMetric(ms(whole), "replay-ms")
			b.ReportMetric(ms(once), "replay-once-ms")
			b.ReportMetric(float64(dels)/float64(b.N), "deletes")
			b.ReportMetric(float64((whole-once).Nanoseconds())/float64(max(repeats, 1))*float64(min(repeats, 1)), "ns/repeat")
		})
	}
}

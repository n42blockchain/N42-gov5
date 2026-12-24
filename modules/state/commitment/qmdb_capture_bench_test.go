// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/qmdb"
)

// captureRows is the lag writer's row buffer (internal.qmdbFlushRows).
type captureRows struct{ rows []qmdb.FlushRow }

func (f *captureRows) Put(table string, key, value []byte) error {
	f.rows = append(f.rows, qmdb.FlushRow{Table: table, Key: key, Value: value})
	return nil
}

func (f *captureRows) Delete(table string, key []byte) error {
	f.rows = append(f.rows, qmdb.FlushRow{Table: table, Key: key, Del: true})
	return nil
}

func (f *captureRows) GrowRows(n, spare int) ([]qmdb.FlushRow, error) {
	at := len(f.rows)
	if cap(f.rows)-at < n {
		f.rows = slices.Grow(f.rows, n+spare)
	}
	f.rows = f.rows[:at+n]
	return f.rows[at:], nil
}

func (f *captureRows) replay(s qmdb.EntryPackStore) error {
	to, finish := qmdb.ReplaySink(s)
	for _, r := range f.rows {
		var err error
		if r.Del {
			err = to.Delete(r.Table, r.Key)
		} else {
			err = to.Put(r.Table, r.Key, r.Value)
		}
		if err != nil {
			return err
		}
	}
	return finish()
}

type memStore map[string][]byte

func (m memStore) Put(table string, k, v []byte) error { m[table+string(k)] = v; return nil }
func (m memStore) Delete(table string, k []byte) error { delete(m, table+string(k)); return nil }
func (m memStore) GetOne(table string, k []byte) ([]byte, error) {
	return m[table+string(k)], nil
}

// BenchmarkCaptureLineG times the row capture of a block of line G as the lag
// writer runs it (StartFlushTo into a row buffer, the eviction of the block
// before included), and the root of the next block, which starts when the
// capture ends. Every block changes the given share of the accounts of
// N42_BENCH_ALLOC. The switches come from the environment; the row buffers
// are replayed, untimed, into a map.
func BenchmarkCaptureLineG(b *testing.B) {
	path := os.Getenv("N42_BENCH_ALLOC")
	if path == "" {
		b.Skip("N42_BENCH_ALLOC names the allocation")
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
	sort.Slice(all, func(i, j int) bool { return string(all[i][:]) < string(all[j][:]) })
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
	for _, share := range []int{100, 91} {
		b.Run(fmt.Sprintf("accounts=%d/share=%d", len(all), share), func(b *testing.B) {
			defer SetRootOpsFromRunForTest("off")()
			defer SetRootOpsUnlockedForTest("on")()
			store := memStore{}
			rc := NewQMDBRootComputer()
			rc.t.SetIndex(qmdb.NewIndexFor(rc.t, 1<<20))
			rc.EnableUndoRecording()
			rc.SetEvictLag(4)
			rc.SetCold(store)
			root := func(m map[types.Address]*account.StateAccount) time.Duration {
				h := NewAccountOpsHint()
				h.MarkBuilt()
				t0 := time.Now()
				if _, err := rc.ComputeRootHinted(m, nil, h); err != nil {
					b.Fatal(err)
				}
				return time.Since(t0)
			}
			const warm = 6
			var took, evict, entries, dead, leaf, pack, after time.Duration
			var rows, dels, uniq int
			root(block(0, share))
			for i := 1; i <= warm+b.N; i++ {
				next := block(i, share)
				buf := &captureRows{}
				c := rc.StartFlushTo(buf, true)
				if _, err := c.Wait(); err != nil {
					b.Fatal(err)
				}
				d := root(next)
				if i > warm {
					st := c.Stats()
					took, after = took+c.Took(), after+d
					evict, entries, dead = evict+st.Evict, entries+st.Flush.Entries, dead+st.Flush.Dead
					leaf, pack = leaf+st.Flush.Leaf, pack+st.Finish
					rows += len(buf.rows)
					seen := map[string]bool{}
					for _, r := range buf.rows {
						if r.Del {
							dels++
							seen[string(r.Key)] = true
						}
					}
					uniq += len(seen)
				}
				if err := buf.replay(store); err != nil {
					b.Fatal(err)
				}
				rc.CommitFlushed()
			}
			ms := func(d time.Duration, name string) {
				b.ReportMetric(float64(d.Nanoseconds())/float64(b.N)/1e6, name)
			}
			ms(took, "capture-ms")
			ms(entries, "entries-ms")
			ms(dead, "dead-ms")
			ms(leaf, "leaf-ms")
			ms(pack, "pack-ms")
			ms(evict, "evict-ms")
			ms(after, "root-after-ms")
			b.ReportMetric(float64(rows)/float64(b.N), "rows")
			b.ReportMetric(float64(dels)/float64(b.N), "deletes")
			b.ReportMetric(float64(uniq)/float64(b.N), "distinct-deletes")
		})
	}
}

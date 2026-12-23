// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/params"
)

// With N42_CHANGESET_PACK the prepared write stores the same changes for any
// shard count, and a historical read finds the same accounts.
func TestPackedChangesReadAsRows(t *testing.T) {
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	defer SetHistoryIndexDeferredForTest(true)()
	rules := params.MainnetChainConfig.Rules(1)

	run := func(packed bool, shards int) (rows, reads string) {
		defer changeset.SetPackedForTest(packed)()
		defer SetPrepShardsForTest(shards)()
		db := memdb.NewTestDB(t)
		if err := db.Update(context.Background(), func(tx kv.RwTx) error {
			w := NewPlainStateWriterNoHistory(tx)
			for i := 0; i < 4000; i += 2 {
				a := account.StateAccount{Nonce: uint64(i % 7), Initialised: true}
				a.Balance.SetUint64(uint64(5 + i))
				a.CodeHash = emptyCodeHashH
				if err := w.UpdateAccountData(benchAddr(2, i), &a, &a); err != nil {
					return err
				}
			}
			agg := NewHistoryAggregator()
			for _, n := range []uint64{10, 11} {
				p, err := PrepareStateWrite(prepShardsBlock(tx, rules, false), rules, n)
				if err != nil {
					return err
				}
				if !p.Fast() {
					return fmt.Errorf("block %d: not a prepared write", n)
				}
				pw := NewPlainStateWriter(tx, tx, n)
				if err := p.WriteState(tx, pw); err != nil {
					return err
				}
				if err := p.WriteChangeSets(tx, pw); err != nil {
					return err
				}
			}
			if err := changeset.ForRange(tx, modules.AccountChangeSet, 0, 100, func(n uint64, k, v []byte) error {
				rows += fmt.Sprintf("%d %x %x\n", n, k, v)
				agg.AddKey(modules.AccountsHistory, k, n)
				return nil
			}); err != nil {
				return err
			}
			h, err := agg.Prepare(tx)
			if err != nil {
				return err
			}
			if err := h.Apply(tx); err != nil {
				return err
			}
			for _, at := range []uint64{10, 11, 12} {
				r := NewPlainState(tx, at)
				for _, dom := range []byte{1, 2, 3, 4, 9} {
					for i := 0; i < 4000; i += 13 {
						a, err := r.ReadAccountData(benchAddr(dom, i))
						if err != nil {
							return err
						}
						if a != nil {
							reads += fmt.Sprintf("%d %d %d: %d %s\n", at, dom, i, a.Nonce, a.Balance.String())
						}
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("packed %v, %d shards: %v", packed, shards, err)
		}
		return rows, reads
	}
	rows, reads := run(false, 1)
	if len(rows) == 0 || len(reads) == 0 {
		t.Fatal("nothing to compare")
	}
	for _, shards := range []int{1, 8, 13} {
		r, d := run(true, shards)
		if r != rows {
			t.Errorf("%d shards: the changes differ", shards)
		}
		if d != reads {
			t.Errorf("%d shards: the historical accounts differ", shards)
		}
	}
}

// BenchmarkChangeSetForms times the writer's part, the append of a block's
// encoded account changes, on a store on disk (N42_BENCH_DIR); every block
// changes the same N42_BENCH_ACCOUNTS accounts, as in line G.
func BenchmarkChangeSetForms(b *testing.B) {
	dir := os.Getenv("N42_BENCH_DIR")
	if dir == "" {
		b.Skip("N42_BENCH_DIR names a directory on the disk in question")
	}
	modules.N42Init()
	n, _ := strconv.Atoi(os.Getenv("N42_BENCH_ACCOUNTS"))
	if n == 0 {
		n = 313000
	}
	const shards = 8 // as the prepared write encodes them
	for _, pack := range []bool{false, true, false, true} {
		b.Run("pack="+strconv.FormatBool(pack), func(b *testing.B) {
			defer changeset.SetPackedForTest(pack)()
			d, err := os.MkdirTemp(dir, "chgpack-")
			if err != nil {
				b.Fatal(err)
			}
			defer os.RemoveAll(d)
			db, err := mdbx.NewMDBX(log.New()).Path(d).MapSize(64 * datasize.GB).
				WithTableCfg(func(kv.TableCfg) kv.TableCfg { return modules.N42TableCfg }).Open(context.Background())
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			var encode, put, commit time.Duration
			for i := 0; i < b.N; i++ {
				var acct []ChangeSetRow
				for s := 0; s < shards; s++ {
					w := NewChangeSetWriterPlain(nil, uint64(i+1))
					for j := s * n / shards; j < (s+1)*n/shards; j++ {
						a := benchAddr(0, j)
						a[0] = byte(s*256/shards) | a[0]&(256/shards-1) // the shard's address range
						w.accountChanges[a] = make([]byte, 14)
					}
					t := time.Now()
					a, _, err := w.EncodeChangeSets()
					if err != nil {
						b.Fatal(err)
					}
					encode += time.Since(t)
					acct = append(acct, a...)
				}
				tx, err := db.BeginRw(context.Background())
				if err != nil {
					b.Fatal(err)
				}
				t1 := time.Now()
				if err := AppendChangeSetRows(tx, acct, nil); err != nil {
					tx.Rollback()
					b.Fatal(err)
				}
				t2 := time.Now()
				if err := tx.Commit(); err != nil {
					b.Fatal(err)
				}
				put, commit = put+t2.Sub(t1), commit+time.Since(t2)
			}
			ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1e3 / float64(b.N) }
			b.ReportMetric(ms(encode), "encode-cpu-ms/block")
			b.ReportMetric(ms(put), "put-ms/block")
			b.ReportMetric(ms(commit), "commit-ms/block")
		})
	}
}

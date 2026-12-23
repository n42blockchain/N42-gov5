// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math/rand"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
)

// BenchmarkEntryPackFlush times the writer's part of the tree flush, the
// replay of the captured rows, on a store on disk. Every block changes 91% of
// N42_BENCH_ACCOUNTS accounts, as in line G. The commit is not durable:
// it is measured beside, not as the disk's figure.
func BenchmarkEntryPackFlush(b *testing.B) {
	dir := os.Getenv("N42_BENCH_DIR")
	if dir == "" {
		b.Skip("N42_BENCH_DIR names a directory on the disk in question")
	}
	modules.N42Init()
	n, _ := strconv.Atoi(os.Getenv("N42_BENCH_ACCOUNTS"))
	if n == 0 {
		n = 313000
	}
	for _, pack := range []bool{false, true, false, true} {
		b.Run("pack="+strconv.FormatBool(pack), func(b *testing.B) {
			defer qmdb.SetEntryPackForTest(pack)()
			d, err := os.MkdirTemp(dir, "entrypack-")
			if err != nil {
				b.Fatal(err)
			}
			defer os.RemoveAll(d)
			db := benchDB(b, d)
			defer db.Close()
			tr := qmdb.New()
			// Line G's legs delete the rows of replaced entries, as many as they put.
			tr.SetRetainDeadEntryRows(os.Getenv("N42_BENCH_RETAIN") == "1")
			pick := rand.New(rand.NewSource(1))
			var through uint64
			var capture, replay, commit time.Duration
			one := func(round int) {
				for i := 0; i < n; i++ {
					if round > 0 && pick.Intn(1000) >= 910 {
						continue // a block of line G changes 91% of the accounts
					}
					var num [8]byte
					binary.BigEndian.PutUint64(num[:], uint64(i))
					k := qmdb.Hash(sha256.Sum256(num[:])) // the index needs spread keys
					v := make([]byte, 24)
					binary.BigEndian.PutUint64(v, uint64(round))
					tr.Set(k, v)
				}
				tr.Root()
				rows := &qmdbFlushRows{}
				tc := time.Now()
				sink, finish := qmdb.FlushSink(rows, false)
				next, _, err := tr.FlushTo(sink, through)
				if err == nil {
					err = finish()
				}
				if err != nil {
					b.Fatal(err)
				}
				capture += time.Since(tc)
				tx, err := db.BeginRw(context.Background())
				if err != nil {
					b.Fatal(err)
				}
				defer tx.Rollback()
				t0 := time.Now()
				if err := rows.replay(tx); err != nil {
					b.Fatal(err)
				}
				t1 := time.Now()
				if err := tx.Commit(); err != nil {
					b.Fatal(err)
				}
				replay, commit = replay+t1.Sub(t0), commit+time.Since(t1)
				tr.CommitFlush()
				through = next
				tr.EvictThrough(next)
			}
			for r := 0; r < 5; r++ {
				one(r)
			}
			capture, replay, commit = 0, 0, 0
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				one(5 + i)
			}
			b.ReportMetric(float64(capture.Microseconds())/1000/float64(b.N), "capture-ms/block")
			b.ReportMetric(float64(replay.Microseconds())/1000/float64(b.N), "replay-ms/block")
			b.ReportMetric(float64(commit.Microseconds())/1000/float64(b.N), "commit-ms/block")
		})
	}
}

func benchDB(b *testing.B, dir string) kv.RwDB {
	b.Helper()
	db, err := mdbx.NewMDBX(log.New()).Path(dir).MapSize(64 * datasize.GB).
		WithTableCfg(func(kv.TableCfg) kv.TableCfg { return modules.N42TableCfg }).
		WriteMergeThreshold(4 * 8192).Open(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	return db
}

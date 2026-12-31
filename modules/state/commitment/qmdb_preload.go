// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/mmap"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/log"
)

const (
	qmdbPreloadThreads = 16
	qmdbPreloadParts   = 256
)

// PreloadQMDB reads the pages that loading the forest needs with several
// threads, so that the load, which reads one row after the other, finds them in
// the page cache. It changes nothing: a failure is logged and the load reads
// the pages itself. It is left out when the pages would take more than half of
// the available memory.
func PreloadQMDB(ctx context.Context, db kv.RoDB) {
	t0 := time.Now()
	size, err := preloadQMDB(ctx, db, availableMemory()/2)
	if err != nil {
		log.Warn("QMDB pages not read ahead of the load", "reason", err)
		return
	}
	log.Info("QMDB pages read ahead of the load", "MB", size>>20, "elapsed", time.Since(t0))
}

func preloadQMDB(ctx context.Context, db kv.RoDB, limit uint64) (uint64, error) {
	var nextSlot, size uint64
	if err := db.View(ctx, func(tx kv.Tx) error {
		v, err := tx.GetOne(qmdb.MetaTable, []byte("nextSlot"))
		if err != nil || len(v) != 8 {
			return err
		}
		nextSlot = binary.BigEndian.Uint64(v)
		for _, table := range []string{qmdb.TwigTable, qmdb.EntryTable} {
			n, err := tx.BucketSize(table)
			if err != nil {
				return err
			}
			size += n
		}
		// Of a leaf blob only the first page is touched, to see that it is there.
		size += nextSlot / qmdb.TwigSize * uint64(os.Getpagesize())
		return nil
	}); err != nil || nextSlot == 0 {
		return 0, err
	}
	if size > limit {
		return 0, fmt.Errorf("they take %d MB, the limit is %d MB", size>>20, limit>>20)
	}
	var next atomic.Uint64
	g, ctx := errgroup.WithContext(ctx)
	for range min(qmdbPreloadThreads, runtime.NumCPU()) {
		g.Go(func() error {
			return db.View(ctx, func(tx kv.Tx) error {
				for part := next.Add(1) - 1; part < 3*qmdbPreloadParts; part = next.Add(1) - 1 {
					table, rows := qmdb.EntryTable, nextSlot
					if part >= qmdbPreloadParts {
						table, rows = qmdb.TwigTable, nextSlot/qmdb.TwigSize+1
					}
					if part >= 2*qmdbPreloadParts {
						table = qmdb.LeavesTable
					}
					part %= qmdbPreloadParts
					if err := touchRows(ctx, tx, table, rows*part/qmdbPreloadParts, rows*(part+1)/qmdbPreloadParts); err != nil {
						return err
					}
				}
				return nil
			})
		})
	}
	return size, g.Wait()
}

// touchRows walks the rows of table with the 8-byte keys from (included) to to.
func touchRows(ctx context.Context, tx kv.Tx, table string, from, to uint64) error {
	c, err := tx.Cursor(table)
	if err != nil {
		return err
	}
	defer c.Close()
	end := binary.BigEndian.AppendUint64(nil, to)
	k, _, err := c.Seek(binary.BigEndian.AppendUint64(nil, from))
	for ; err == nil && k != nil && bytes.Compare(k, end) < 0; k, _, err = c.Next() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return err
}

// availableMemory is what the host can give without pushing anything out, at
// most the memory limit of this process; 0 where the host doesn't tell.
func availableMemory() uint64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	_, rest, ok := bytes.Cut(b, []byte("MemAvailable:"))
	var kb uint64
	if !ok {
		return 0
	}
	if _, err := fmt.Sscan(string(rest[:min(len(rest), 40)]), &kb); err != nil {
		return 0
	}
	return min(kb<<10, mmap.TotalMemory())
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"context"

	"golang.org/x/sync/errgroup"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
)

// PrepareHistoryFold is Prepare over the changesets of blocks (from, to],
// with the accounts split by address over workers goroutines. The shards are
// in address order, so their rows put one after the other are the rows of one
// serial Prepare. Each goroutine has a read transaction of its own: the
// caller must hold none, and must hold HistoryIndexMu.
func PrepareHistoryFold(ctx context.Context, db kv.RoDB, from, to uint64, workers int) (*PreparedHistory, error) {
	workers = min(max(workers, 1), 256)
	parts := make([]*PreparedHistory, workers+1)
	g, ctx := errgroup.WithContext(ctx)
	for w := range workers {
		lo := make([]byte, 20)
		lo[0] = byte(w * 256 / workers)
		var hi []byte
		if w+1 < workers {
			hi = make([]byte, 20)
			hi[0] = byte((w + 1) * 256 / workers)
		}
		g.Go(func() error {
			return db.View(ctx, func(tx kv.Tx) (err error) {
				agg := NewHistoryAggregator()
				for n := from + 1; n <= to; n++ {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := changeset.WalkAccountRange(tx, n, lo, hi, func(k, _ []byte) error {
						agg.AddKey(modules.AccountsHistory, k, n)
						return nil
					}); err != nil {
						return err
					}
				}
				parts[w], err = agg.Prepare(tx)
				return err
			})
		})
	}
	g.Go(func() error {
		return db.View(ctx, func(tx kv.Tx) (err error) {
			agg := NewHistoryAggregator()
			err = changeset.ForEach(tx, modules.StorageChangeSet, modules.EncodeBlockNumber(from+1), func(n uint64, k, _ []byte) error {
				if n > to {
					return errFoldRangeDone
				}
				agg.AddKey(modules.StorageHistory, k, n)
				return nil
			})
			if err != nil && err != errFoldRangeDone {
				return err
			}
			parts[workers], err = agg.Prepare(tx)
			return err
		})
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	n := 0
	for _, p := range parts {
		n += len(p.rows)
	}
	all := &PreparedHistory{rows: make([]preparedHistoryRow, 0, n)}
	for _, p := range parts {
		all.rows = append(all.rows, p.rows...)
	}
	return all, nil
}

type foldRangeDone struct{}

func (foldRangeDone) Error() string { return "fold range done" }

var errFoldRangeDone error = foldRangeDone{}

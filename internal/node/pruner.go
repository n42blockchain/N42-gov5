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
//
// State and history Pruner. Runs on a background context, iterating
// MDBX buckets in chunks to delete state entries older than the
// configured retention window while keeping the JMT reference
// counts consistent with online GC.

package node

import (
	"context"
	"encoding/binary"
	"time"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

// SnapshotBoundary provides the oldest retained snapshot block number so
// that the pruner does not delete changesets still needed for snapshot reads.
type SnapshotBoundary interface {
	OldestRetainedBlock() uint64
}

// Pruner runs background pruning of historical blockchain data.
type Pruner struct {
	db     kv.RwDB
	config conf.PruneConfig
	hp     HealthProvider // used to get current block number
	snap   SnapshotBoundary
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	lastPrunedBlock uint64 // tracks the last block at which pruning was triggered

	// historyResume is where the next pass over each history table continues
	// (nil = from the start). A pass deletes at most `limit` rows; without a
	// resume point every cycle rescanned the table from First() through the
	// rows it had just decided to keep.
	historyResume map[string][]byte
}

// NewPruner creates a new Pruner. Does not start pruning until Start is called.
// snap may be nil if snapshot system is disabled.
func NewPruner(db kv.RwDB, config conf.PruneConfig, hp HealthProvider, snap SnapshotBoundary) *Pruner {
	ctx, cancel := context.WithCancel(context.Background())
	return &Pruner{
		db:     db,
		config: config,
		hp:     hp,
		snap:   snap,
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
}

// Start begins the background pruning loop.
func (p *Pruner) Start() {
	go p.loop()
	log.Info("Pruner started",
		"mode", p.config.Mode,
		"retention", p.config.BlockRetention,
		"interval", p.config.PruneInterval,
		"batch_limit", p.config.PruneBatchLimit,
		"prune_receipts", p.config.PruneReceipts,
	)
}

// Stop signals the pruner to stop and waits for it to finish.
func (p *Pruner) Stop() {
	p.cancel()
	<-p.done
	log.Info("Pruner stopped")
}

// loop is the main pruning loop. It polls the current block number
// and triggers pruning when enough new blocks have been produced.
func (p *Pruner) loop() {
	defer close(p.done)

	// Poll every 10 seconds; pruning is only triggered when
	// currentBlock - lastPrunedBlock >= PruneInterval.
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
			p.maybePrune()
		}
	}
}

// maybePrune checks whether pruning should run and executes it.
func (p *Pruner) maybePrune() {
	currentBlock := p.hp.CurrentBlock()
	if currentBlock == 0 {
		return
	}

	// Guard against uint64 underflow (e.g. after reorg)
	if currentBlock <= p.lastPrunedBlock {
		return
	}

	// Only prune if enough new blocks have accumulated since last run
	if currentBlock-p.lastPrunedBlock < p.config.PruneInterval {
		return
	}

	// Compute the block boundary: prune everything older than this
	if currentBlock <= p.config.BlockRetention {
		return // not enough history yet
	}
	pruneTo := currentBlock - p.config.BlockRetention

	// Respect snapshot boundary: never prune changesets that are needed to
	// reconstruct state at the oldest retained snapshot height.
	if p.snap != nil {
		oldest := p.snap.OldestRetainedBlock()
		if oldest > 0 && pruneTo > oldest {
			pruneTo = oldest
		}
	}

	if err := p.prune(pruneTo); err != nil {
		log.Error("Pruning failed", "pruneTo", pruneTo, "err", err)
		return
	}

	p.lastPrunedBlock = currentBlock
}

// prune removes historical data older than pruneTo.
func (p *Pruner) prune(pruneTo uint64) error {
	start := time.Now()
	limit := p.config.PruneBatchLimit
	if limit <= 0 {
		limit = conf.DefaultPruneBatchLimit
	}

	logEvery := time.NewTicker(30 * time.Second)
	defer logEvery.Stop()

	if err := changeset.RefusePacked(); err != nil {
		return err
	}

	// Publish the new horizon BEFORE deleting anything: historical state
	// queries below it are refused from now on instead of silently reading
	// half-pruned changesets (api.State / rawdb.CheckHistoricalState).
	if err := p.db.Update(p.ctx, func(tx kv.RwTx) error {
		return rawdb.RaiseStatePrunedBelow(tx, pruneTo)
	}); err != nil {
		return err
	}

	// Drain the two DupSort changeset tables in bounded, separately-committed
	// batches. Each batch is its own MDBX write transaction, so dirty pages flush
	// between commits — a first-time prune of a large backlog no longer deletes
	// every changeset group in one unbounded transaction (Windows WriteMap OOM).
	if err := p.pruneDupSortBatched(modules.AccountChangeSet, pruneTo, limit, logEvery); err != nil {
		return err
	}
	if err := p.pruneDupSortBatched(modules.StorageChangeSet, pruneTo, limit, logEvery); err != nil {
		return err
	}

	// History and receipts/logs are regular tables already capped at `limit`
	// rows per cycle; keep them in a single bounded transaction.
	//
	// The deferred history fold prepares a key's last chunk outside its write
	// transaction; HistoryIndexMu keeps this prune from landing between that
	// read and the fold's write, which would put pruned rows back.
	state.HistoryIndexMu.Lock()
	// Resume points advance only once the tx commits: a rolled-back pass must
	// be retried from where it started, not skipped.
	resume := map[string][]byte{}
	err := p.db.Update(p.ctx, func(tx kv.RwTx) error {
		// Prune account history (regular table, key = address + shard_id)
		for _, table := range []string{
			modules.AccountsHistory, // key = address + shard_id
			modules.StorageHistory,  // key = address + key + shard_id
		} {
			next, err := pruneHistoryTableFrom(tx, table, p.historyResume[table], pruneTo, limit, p.ctx)
			if err != nil {
				return err
			}
			resume[table] = next
		}

		// Optionally prune receipts and logs
		if p.config.PruneReceipts {
			if err := rawdb.PruneTable(tx, modules.Receipts, pruneTo, p.ctx, limit); err != nil {
				return err
			}
			if err := rawdb.PruneTable(tx, modules.Log, pruneTo, p.ctx, limit); err != nil {
				return err
			}
		}

		return nil
	})
	state.HistoryIndexMu.Unlock()

	if err != nil {
		return err
	}
	if p.historyResume == nil {
		p.historyResume = map[string][]byte{}
	}
	for table, next := range resume {
		p.historyResume[table] = next
	}

	elapsed := time.Since(start)
	log.Info("Pruning completed", "pruneTo", pruneTo, "elapsed", elapsed.Truncate(time.Millisecond))
	return nil
}

// pruneDupSortBatched deletes changesets below pruneTo from a DupSort table in
// bounded batches, committing each batch in its own transaction so no single
// commit accumulates an unbounded dirty-page set. It loops until the table is
// drained to pruneTo or the context is cancelled.
func (p *Pruner) pruneDupSortBatched(table string, pruneTo uint64, limit int, logEvery *time.Ticker) error {
	for {
		select {
		case <-p.ctx.Done():
			return p.ctx.Err()
		default:
		}
		var done bool
		err := p.db.Update(p.ctx, func(tx kv.RwTx) error {
			var e error
			done, e = rawdb.PruneTableDupSort(tx, table, "prune", pruneTo, limit, logEvery, p.ctx)
			return e
		})
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

// pruneHistoryTable prunes a history table where the last 8 bytes of the key
// are the shard ID (block number). We delete entries whose shard ID < pruneTo.
func pruneHistoryTable(tx kv.RwTx, table string, pruneTo uint64, limit int, ctx context.Context) error {
	_, err := pruneHistoryTableFrom(tx, table, nil, pruneTo, limit, ctx)
	return err
}

// pruneHistoryTableFrom is pruneHistoryTable starting at key `from` (nil: the
// first key). It returns the key to resume from on the next call: the first
// key not yet examined when the delete limit was hit, nil when the pass
// reached the end of the table (the next pass starts over).
func pruneHistoryTableFrom(tx kv.RwTx, table string, from []byte, pruneTo uint64, limit int, ctx context.Context) ([]byte, error) {
	c, err := tx.RwCursor(table)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	var k []byte
	if from == nil {
		k, _, err = c.First()
	} else {
		k, _, err = c.Seek(from)
	}
	i := 0
	for ; k != nil; k, _, err = c.Next() {
		if err != nil {
			return nil, err
		}
		if i >= limit {
			return append([]byte(nil), k...), nil
		}

		// History table keys end with 8-byte shard ID (block number)
		if len(k) < 8 {
			continue
		}
		shardID := binary.BigEndian.Uint64(k[len(k)-8:])
		if shardID >= pruneTo {
			continue // keep this entry
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		if err := c.DeleteCurrent(); err != nil {
			return nil, err
		}
		i++
	}
	if err != nil {
		return nil, err
	}
	return nil, nil
}

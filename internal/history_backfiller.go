// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

// HistoryBackfiller builds the AccountHistory/StorageHistory inverted index
// OUTSIDE the block-commit transaction, by reading the changesets back.
//
// Why this can exist at all: the index is a pure function of the changesets,
// and the changesets are already durable when the block commits. So nothing has
// to be handed out of the commit path — the backfiller re-reads rows that are
// on disk. That also makes it crash-safe by construction: on restart it resumes
// from the marker, and the marker is written in the same transaction as the
// index rows it describes.
//
// Why it might be worth it: measured on this fleet, writing the index inline
// costs 130 ms of its own phase AND 266 ms of mdbx_txn_commit paying for the
// pages those scattered rows dirty — 391 ms of a 665 ms write path. Off the
// commit path that cost leaves the block's critical section. Whether it leaves
// the CHAIN's critical path is the question this component exists to measure:
// the work still has to happen, and a backfiller competing for the same cores
// and the same MDBX write lock may give back what it saved.
//
// The interlock: while the marker is behind the head, all historical queries
// must be REFUSED, including queries below the marker that may need a later
// change. An index known to be behind is safe; one silently behind is the
// failure mode this whole design exists to prevent,
// because HistoricalStateReader reads a missing entry as "untouched" and falls
// back to the CURRENT value.
type HistoryBackfiller struct {
	db       kv.RwDB
	head     func() uint64
	batch    uint64 // current fold size in blocks; halved on a full transaction, restored on success
	maxBatch uint64
	interval time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	// started guards Stop: waiting on `done` when loop() was never launched
	// blocks for the full timeout. A node that builds a backfiller and returns
	// on an earlier startup error would pay that on every shutdown, and the
	// tests paid 10 s each until this existed.
	started bool
	mu      sync.Mutex
	// nosyncUnsupported: the store has no UpdateNosync (fold yield falls
	// back to synced commits). Fold goroutine only.
	nosyncUnsupported bool
}

// NewHistoryBackfiller builds a backfiller. head must return the current chain
// height; batch caps how many blocks one flush covers, so a single transaction
// cannot grow without bound on a node that has fallen far behind.
func NewHistoryBackfiller(db kv.RwDB, head func() uint64, batch uint64, interval time.Duration) *HistoryBackfiller {
	if batch == 0 {
		batch = 256
	}
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &HistoryBackfiller{db: db, head: head, batch: batch, maxBatch: batch, interval: interval,
		ctx: ctx, cancel: cancel, done: make(chan struct{})}
}

func (b *HistoryBackfiller) Start() {
	b.mu.Lock()
	if b.started {
		b.mu.Unlock()
		return
	}
	b.started = true
	b.mu.Unlock()
	b.seedMarker()
	go b.loop()
}

// seedMarker sets the marker to the current head the FIRST time deferred mode
// runs on a database, because everything up to that point was indexed inline
// and is already complete.
//
// Without this the marker starts at 0 and under-claims the entire chain. The
// index is correct for [0, head] -- the node wrote it synchronously until this
// mode was switched on -- but the interlock, which trusts the marker rather
// than the table, refuses every query below it. Measured on the qs fleet at
// 13.66M blocks: the marker advanced 256 blocks per 2 s tick, so it would have
// needed about thirty hours to describe an index that was already complete,
// and historical queries were refused for all of it. Fail-safe, and useless.
//
// Seeding is only correct on the FIRST run: a marker that already exists
// describes real backfill progress and must not be moved forward, or the gap
// between it and the head would be claimed as covered when it is not. That is
// the one direction this component must never move the marker.
func (b *HistoryBackfiller) seedMarker() {
	if _, ok, err := b.readMarker(); err != nil || ok {
		return // already seeded, or unreadable: leave it alone
	}
	head := b.head()
	if head == 0 {
		return // nothing to seed against yet; the next tick starts from 0
	}
	if err := b.db.Update(b.ctx, func(tx kv.RwTx) error {
		// Re-check inside the write transaction: two starts racing must not
		// let the second overwrite real progress made by the first.
		if _, ok, err := rawdb.ReadHistoryIndexedThrough(tx); err != nil || ok {
			return err
		}
		return rawdb.WriteHistoryIndexedThrough(tx, head)
	}); err != nil {
		log.Warn("history backfill marker seed failed; queries stay refused until it catches up", "err", err)
		return
	}
	log.Info("history backfill marker seeded at the current head", "head", head,
		"reason", "blocks up to here were indexed inline and are already complete")
}

func (b *HistoryBackfiller) Stop() {
	b.mu.Lock()
	started := b.started
	b.mu.Unlock()
	b.cancel()
	if !started {
		return // nothing to wait for; see the comment on `started`
	}
	select {
	case <-b.done:
	case <-time.After(10 * time.Second):
		log.Warn("history backfiller did not stop within 10s")
	}
}

// IndexedThrough reports the highest block covered by the index, and whether
// the marker exists at all. A missing marker means nothing is covered — the
// caller must not read that as "everything".
//
// A READ FAILURE returns the same (0, false) as a missing marker, deliberately.
// The only caller that matters is the interlock, and for it both answers mean
// the same thing: coverage cannot be established, so refuse. Failing closed on
// a transient read is the correct direction — the alternative is answering a
// historical query from current PlainState because the marker was briefly
// unreadable. Callers wanting to distinguish the two must read the marker
// themselves; this method does not, and does not pretend to.
func (b *HistoryBackfiller) IndexedThrough() (uint64, bool) {
	var n uint64
	var ok bool
	if err := b.db.View(b.ctx, func(tx kv.Tx) error {
		var err error
		n, ok, err = rawdb.ReadHistoryIndexedThrough(tx)
		return err
	}); err != nil {
		return 0, false
	}
	return n, ok
}

func (b *HistoryBackfiller) loop() {
	defer close(b.done)
	t := time.NewTicker(b.interval)
	defer t.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-t.C:
			// Fold until caught up (a long interval must not leave the marker
			// falling behind by more than one batch a tick), then stop.
			for {
				folded, err := b.stepFold()
				if err != nil {
					if strings.Contains(err.Error(), "MDBX_TXN_FULL") && b.batch > 1 {
						b.batch /= 2
						log.Warn("history backfill: a fold overflowed the transaction; halving the batch", "batch", b.batch, "err", err)
					} else {
						log.Warn("history backfill step failed; will retry", "err", err)
					}
					break
				}
				if !folded {
					break
				}
				if b.batch < b.maxBatch {
					b.batch *= 2
					if b.batch > b.maxBatch {
						b.batch = b.maxBatch
					}
				}
				select {
				case <-b.ctx.Done():
					return
				default:
				}
			}
		}
	}
}

// step folds one batch of changesets into the index. Returns nil when there is
// nothing to do.
// step folds one batch; kept for the tests and callers that only need the
// error.
func (b *HistoryBackfiller) step() error {
	_, err := b.stepFold()
	return err
}

// stepFold folds one batch of changesets into the index; folded reports
// whether there was anything to fold.
//
// Only the puts and the marker run in the write transaction. Reading the
// changesets, reading each key's last index chunk, the unions and the encodes
// run under a read transaction first: inside the write transaction they held
// the MDBX writer 0.6-8.5 s every fold on the qs fleet (round 35zzo, ~46k hot
// accounts), and every block write queued behind them. HistoryIndexMu keeps
// the pruner out between the read and the write, and the marker is checked
// again before the rows go in.
func (b *HistoryBackfiller) stepFold() (folded bool, err error) {
	state.HistoryIndexMu.Lock()
	defer state.HistoryIndexMu.Unlock()

	from, seeded, err := b.readMarker()
	if err != nil {
		return false, err
	}
	head := b.head()
	if head == 0 || head <= from {
		return false, nil
	}
	if lagWriteDeferBG {
		// Yield to the lag writer while it is busy, until a full batch is
		// pending (lag_write_bg_gate.go).
		maxBehind := lagWriteDeferBGMaxBlocks
		if maxBehind == 0 {
			maxBehind = b.maxBatch
		}
		if head-from < maxBehind && lagBGGate.activeWithin(lagWriteDeferBGIdle) {
			return false, nil
		}
	}
	to := from + b.foldSize(head-from)
	if to > head {
		to = head
	}
	// Blocks imported with deferred catch-up history keep their changesets
	// in ChangeSetStaged until the gap backfiller restores them; folding past
	// the first one would claim them indexed with no entries.
	if err := b.db.View(b.ctx, func(tx kv.Tx) error {
		sFrom, _, ok, err := changeset.StagedRange(tx)
		if err == nil && ok && sFrom <= to {
			to = sFrom - 1
		}
		return err
	}); err != nil {
		return false, err
	}
	if to <= from {
		return false, nil
	}

	tPrep := time.Now()
	var prepared *state.PreparedHistory
	if w := historyFoldWorkers; w > 1 {
		if prepared, err = state.PrepareHistoryFold(b.ctx, b.db, from, to, w); err != nil {
			return false, err
		}
	} else {
		agg := state.NewHistoryAggregator()
		if err := b.db.View(b.ctx, func(tx kv.Tx) error {
			for _, spec := range []struct{ cs, hist string }{
				{modules.AccountChangeSet, modules.AccountsHistory},
				{modules.StorageChangeSet, modules.StorageHistory},
			} {
				start := modules.EncodeBlockNumber(from + 1)
				if err := changeset.ForEach(tx, spec.cs, start, func(blockN uint64, k, _ []byte) error {
					// ForEach walks to the end of the table; stop at the batch edge
					// rather than folding blocks the marker will not cover.
					if blockN > to {
						return errStopWalk
					}
					if blockN <= from {
						return nil
					}
					agg.AddKey(spec.hist, k, blockN)
					return nil
				}); err != nil && err != errStopWalk {
					return err
				}
			}
			var err error
			prepared, err = agg.Prepare(tx)
			return err
		}); err != nil {
			return false, err
		}
	}
	prepMs := time.Since(tPrep).Milliseconds()

	// The rows go in over write transactions of at most historyFoldTxnBudget
	// of puts each, with a pause between them so a block write waiting for
	// the MDBX writer takes it (P7: one transaction per fold held the writer
	// 0.4-2.1 s on S99, ~20k rows dirtying 80-97 MB, and the block writes
	// queued behind it). The marker goes in with the LAST rows only. A crash
	// between transactions leaves the marker at from and some rows put; the
	// range is folded again on restart and, because the rows are puts of
	// unions, produces the same rows (PreparedHistory.ApplyFrom). The marker
	// can never get ahead of its rows, which is the case that would let a
	// query read a gap as untouched.
	stale := false
	next := 0
	yieldOn, nosync := historyFoldYields()
	var ys historyFoldYieldStats
	tFold := time.Now()
	for {
		last := false
		if lagWriteDeferBG || yieldOn {
			// Begin right after a lag write commits, not in its way.
			ys.gateWait += lagBGGate.waitClosed(lagWriteDeferBGWait, b.ctx.Done())
		}
		body := func(tx kv.RwTx) error {
			cur, ok, err := rawdb.ReadHistoryIndexedThrough(tx)
			if err != nil {
				return err
			}
			if cur != from || ok != seeded {
				stale = true
				return nil
			}
			var n int
			if yieldOn {
				var yielded bool
				n, yielded, err = prepared.ApplyFromUntil(tx, next, historyFoldYieldTxn, historyFoldWriterWanted)
				if yielded {
					ys.yields++
				}
			} else {
				n, err = prepared.ApplyFrom(tx, next, historyFoldTxnBudget)
			}
			if err != nil {
				return err
			}
			ys.rows += n - next
			next = n
			if next < prepared.Len() {
				return nil
			}
			last = true
			return rawdb.WriteHistoryIndexedThrough(tx, to)
		}
		if yieldOn {
			if err := b.foldUpdateYield(body, &ys, nosync); err != nil {
				return false, err
			}
		} else if err := b.db.Update(b.ctx, body); err != nil {
			return false, err
		}
		if stale || last {
			break
		}
		if fn := historyFoldBetweenTxnsForTest; fn != nil {
			if err := fn(); err != nil {
				return false, err
			}
		}
		select {
		case <-b.ctx.Done():
			return false, b.ctx.Err()
		case <-time.After(historyFoldYield):
		}
	}
	if yieldOn {
		log.Info("history fold", "from", from, "to", to, "rows", ys.rows, "txns", ys.txns, "yields", ys.yields,
			"heldMaxUs", ys.heldMax.Microseconds(), "heldSumUs", ys.heldSum.Microseconds(),
			"gateWaitUs", ys.gateWait.Microseconds(), "nosync", ys.nosync, "prepMs", prepMs, "totalMs", time.Since(tFold).Milliseconds(), "stale", stale)
	}
	if stale {
		log.Warn("history backfill: marker moved while the fold was prepared; dropped", "from", from, "to", to)
		return false, nil
	}
	return true, nil
}

// historyFoldWorkers (N42_HISTORY_FOLD_WORKERS, default 1: off) is how many
// goroutines prepare a fold's rows, split by address.
var historyFoldWorkers = envCount("N42_HISTORY_FOLD_WORKERS", 1)

// historyFoldBehindMax (N42_HISTORY_FOLD_BEHIND_MAX, default 0: off) lets one
// fold cover up to that many blocks while the index is more than a normal
// batch behind. A fold writes each touched key once whatever its number of
// blocks, so a larger one catches up with less writing.
var historyFoldBehindMax = envCount("N42_HISTORY_FOLD_BEHIND_MAX", 0)

func envCount(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n >= 0 {
		return n
	}
	return def
}

// foldSize is the number of blocks the next fold may cover, behind blocks
// being unindexed. It is the normal batch again as soon as no more than that
// is missing, and after a fold that overflowed its transaction.
func (b *HistoryBackfiller) foldSize(behind uint64) uint64 {
	if b.batch < b.maxBatch || behind <= b.batch {
		return b.batch
	}
	size := uint64(historyFoldBehindMax)
	if size > behind {
		size = behind
	}
	if size < b.batch {
		size = b.batch
	}
	return size
}

// historyFoldTxnBudget bounds the puts of one fold write transaction
// (N42_HISTORY_FOLD_TXN_MS, default 30 ms; the commit adds its own few ms).
var historyFoldTxnBudget = envMillis("N42_HISTORY_FOLD_TXN_MS", 30*time.Millisecond)

// historyFoldBetweenTxnsForTest, when set, runs between two fold write
// transactions; an error stops the fold there (tests: a crash mid-fold).
var historyFoldBetweenTxnsForTest func() error

// historyFoldYield is the pause between two fold write transactions, in
// which a waiting block write takes the MDBX writer.
var historyFoldYield = envMillis("N42_HISTORY_FOLD_YIELD_MS", 5*time.Millisecond)

func envMillis(name string, def time.Duration) time.Duration {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return def
}

func (b *HistoryBackfiller) readMarker() (uint64, bool, error) {
	var n uint64
	var ok bool
	err := b.db.View(b.ctx, func(tx kv.Tx) error {
		var e error
		n, ok, e = rawdb.ReadHistoryIndexedThrough(tx)
		return e
	})
	return n, ok, err
}

// errStopWalk ends a ForEach early without being an error to the caller.
var errStopWalk = stopWalk{}

type stopWalk struct{}

func (stopWalk) Error() string { return "stop walk" }

// HistoryFoldSettings are the worker count of a fold and the lag from which one
// fold may take more blocks (0: never), as in effect.
func HistoryFoldSettings() (workers, behindMax int) {
	return int(historyFoldWorkers), int(historyFoldBehindMax)
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"sync"
	"time"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/state"
)

// Deferred history during range catch-up (--sync.defer-history).
//
// While a range catch-up import holds DeferHistoryForCatchUp, writeBlockWithState
// stages the block's changesets in one ChangeSetStaged row and extends the
// history lag marker instead of writing the AccountChangeSet/StorageChangeSet
// rows and the history index. Nothing here feeds the state root, receipts or
// votes: PlainState and the commitment are written exactly as before.
//
// HistoryGapBackfiller then, once no catch-up is in flight, restores the
// staged rows into the canonical tables (lowest block first) and folds the
// lagging range into the history index in block order. Every step commits
// its data and its progress (staged row deleted, lag marker advanced) in one
// transaction, so a SIGKILL resumes where the last commit left off.

// SetCatchUpDeferHistory enables (or disables) deferred history for range
// catch-up imports on this chain.
func (bc *BlockChain) SetCatchUpDeferHistory(on bool) { bc.catchUpDeferHistoryOn.Store(on) }

// DeferHistoryForCatchUp marks a range catch-up import in flight that may
// defer its history. It returns nil when the feature is off; otherwise the
// caller must call the returned release when the import ends.
func (bc *BlockChain) DeferHistoryForCatchUp() (release func()) {
	if !bc.catchUpDeferHistoryOn.Load() {
		return nil
	}
	bc.catchUpHistDefer.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			bc.catchUpHistDeferEnd.Store(time.Now().UnixNano())
			bc.catchUpHistDefer.Add(-1)
		})
	}
}

// catchUpQuietPeriod is how long after the last deferring catch-up batch the
// backfill waits: range catch-up imports one batch after another, and the
// backfill must not take the writer between two of them.
const catchUpQuietPeriod = 3 * time.Second

// catchUpHistoryDeferred reports whether a block written now should stage its
// changesets.
func (bc *BlockChain) catchUpHistoryDeferred() bool {
	return bc.catchUpHistDefer.Load() > 0
}

// CatchUpHistoryDeferralActive reports whether a deferring catch-up import is
// in flight or ended less than catchUpQuietPeriod ago (the backfiller stays
// out of its way until the node follows the head).
func (bc *BlockChain) CatchUpHistoryDeferralActive() bool {
	if bc.catchUpHistoryDeferred() {
		return true
	}
	end := bc.catchUpHistDeferEnd.Load()
	return end != 0 && time.Since(time.Unix(0, end)) < catchUpQuietPeriod
}

// HistoryGapBackfiller restores deferred catch-up history in the background.
type HistoryGapBackfiller struct {
	db   kv.RwDB
	busy func() bool

	interval    time.Duration
	pause       time.Duration
	stagedBatch int
	foldBatch   uint64

	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	mu      sync.Mutex
	started bool

	// rate caps the backfill at this many blocks per second, separately for
	// the restore and the index phase (0 = unthrottled); paceNext is when
	// the pacer allows the next step (loop goroutine only).
	rate     float64
	paceNext time.Time

	// progress (loop goroutine only)
	running   bool
	startedAt time.Time
	startGap  changeset.HistoryGap
	restored  uint64
	folded    uint64
	lastLog   time.Time
}

// NewHistoryGapBackfiller builds the backfiller. busy reports a catch-up
// import in flight; the backfiller does nothing while it returns true.
func NewHistoryGapBackfiller(db kv.RwDB, busy func() bool) *HistoryGapBackfiller {
	ctx, cancel := context.WithCancel(context.Background())
	if busy == nil {
		busy = func() bool { return false }
	}
	return &HistoryGapBackfiller{
		db: db, busy: busy,
		interval: time.Second, pause: 5 * time.Millisecond,
		stagedBatch: 16, foldBatch: 256,
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}
}

// SetRate bounds the backfill to blocksPerSec blocks per second in each of
// its two phases (restoring staged changesets, then indexing them), so a
// production node can cap the IO it spends; 0 leaves it unthrottled. Call
// before Start.
func (b *HistoryGapBackfiller) SetRate(blocksPerSec float64) {
	if blocksPerSec < 0 {
		blocksPerSec = 0
	}
	b.rate = blocksPerSec
	if blocksPerSec > 0 {
		// About one second of work per index fold, so the pacing stays smooth
		// instead of one 256-block burst followed by a long sleep.
		fb := uint64(blocksPerSec)
		if fb < 1 {
			fb = 1
		}
		if fb < b.foldBatch {
			b.foldBatch = fb
		}
		if sb := int(blocksPerSec); sb < b.stagedBatch {
			if sb < 1 {
				sb = 1
			}
			b.stagedBatch = sb
		}
	}
}

// paceDelay returns how long to wait after a step that started at start and
// processed n blocks, so that the average rate since the pacer last caught
// up stays at or below b.rate. Without a rate it is zero.
func (b *HistoryGapBackfiller) paceDelay(start, now time.Time, n int) time.Duration {
	if b.rate <= 0 || n <= 0 {
		return 0
	}
	if b.paceNext.Before(start) {
		b.paceNext = start // idle time is not banked as credit
	}
	b.paceNext = b.paceNext.Add(time.Duration(float64(n) / b.rate * float64(time.Second)))
	if d := b.paceNext.Sub(now); d > 0 {
		return d
	}
	return 0
}

// Start launches the background loop.
func (b *HistoryGapBackfiller) Start() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.started {
		return
	}
	b.started = true
	go b.loop()
}

// Stop ends the loop and waits for the step in progress.
func (b *HistoryGapBackfiller) Stop() {
	b.mu.Lock()
	started := b.started
	b.mu.Unlock()
	b.cancel()
	if !started {
		return
	}
	select {
	case <-b.done:
	case <-time.After(10 * time.Second):
		log.Warn("history gap backfiller did not stop within 10s")
	}
}

func (b *HistoryGapBackfiller) loop() {
	defer close(b.done)
	lowerThreadPriority()
	t := time.NewTicker(b.interval)
	defer t.Stop()
	for {
		b.runUntilIdle()
		select {
		case <-b.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// runUntilIdle steps until the gap is closed, a catch-up import starts, or
// the backfiller is stopped.
func (b *HistoryGapBackfiller) runUntilIdle() {
	for b.ctx.Err() == nil {
		if b.busy() {
			return
		}
		gap, err := b.gap()
		if err != nil {
			log.Warn("history backfill: reading the gap failed", "err", err)
			return
		}
		if !gap.Active {
			if b.running {
				log.Info("history backfill complete", "from", b.startGap.From, "to", b.startGap.To,
					"restoredBlocks", b.restored, "indexedBlocks", b.folded,
					"elapsed", time.Since(b.startedAt).Truncate(time.Millisecond))
				b.running = false
			}
			return
		}
		if !b.running {
			b.running, b.startedAt, b.startGap, b.restored, b.folded = true, time.Now(), gap, 0, 0
			b.lastLog = b.startedAt
			log.Info("history backfill started", "from", gap.From, "to", gap.To, "rateBlocksPerSec", b.rate)
		}
		stepStart := time.Now()
		n, err := b.Step()
		if err != nil {
			log.Warn("history backfill step failed; will retry", "err", err)
			return
		}
		if time.Since(b.lastLog) >= 10*time.Second {
			b.lastLog = time.Now()
			log.Info("history backfill progress", "gapFrom", gap.From, "gapTo", gap.To,
				"restoredBlocks", b.restored, "indexedBlocks", b.folded,
				"elapsed", time.Since(b.startedAt).Truncate(time.Millisecond))
		}
		if n == 0 {
			return // nothing this step could do (e.g. waiting for the head)
		}
		wait := b.pause
		if d := b.paceDelay(stepStart, time.Now(), n); d > wait {
			wait = d
		}
		select {
		case <-b.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (b *HistoryGapBackfiller) gap() (changeset.HistoryGap, error) {
	var g changeset.HistoryGap
	err := b.db.View(b.ctx, func(tx kv.Tx) error {
		var err error
		g, err = changeset.ReadHistoryGap(tx)
		return err
	})
	return g, err
}

// Step does one unit of work: restore up to stagedBatch staged blocks, or
// else fold up to foldBatch lagging blocks into the history index. It
// returns how many blocks it processed.
func (b *HistoryGapBackfiller) Step() (int, error) {
	n, err := b.restoreStaged()
	if err != nil || n > 0 {
		b.restored += uint64(n)
		return n, err
	}
	f, err := b.foldLag()
	b.folded += f
	return int(f), err
}

func (b *HistoryGapBackfiller) restoreStaged() (int, error) {
	restored := 0
	err := b.db.Update(b.ctx, func(tx kv.RwTx) error {
		restored = 0
		for restored < b.stagedBatch {
			from, _, ok, err := changeset.StagedRange(tx)
			if err != nil || !ok {
				return err
			}
			if _, err := changeset.RestoreStaged(tx, from); err != nil {
				return err
			}
			restored++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return restored, nil
}

// foldLag folds the lowest lagging blocks whose changesets are canonical
// into the history index. Reads and encodes run under a read transaction;
// only the puts and the marker run under the writer (as HistoryBackfiller).
func (b *HistoryGapBackfiller) foldLag() (uint64, error) {
	state.HistoryIndexMu.Lock()
	defer state.HistoryIndexMu.Unlock()

	var (
		lag      changeset.HistoryLag
		to       uint64
		prepared *state.PreparedHistory
		work     bool
	)
	if err := b.db.View(b.ctx, func(tx kv.Tx) error {
		var ok bool
		var err error
		lag, ok, err = changeset.ReadHistoryLag(tx)
		if err != nil || !ok {
			return err
		}
		to = lag.To
		if lim := lag.From + b.foldBatch - 1; to > lim {
			to = lim
		}
		if sFrom, _, sOk, err := changeset.StagedRange(tx); err != nil {
			return err
		} else if sOk && sFrom <= to {
			if sFrom <= lag.From {
				return nil // the next block is still staged
			}
			to = sFrom - 1
		}
		work = true
		agg := state.NewHistoryAggregator()
		for _, spec := range []struct{ cs, hist string }{
			{modules.AccountChangeSet, modules.AccountsHistory},
			{modules.StorageChangeSet, modules.StorageHistory},
		} {
			if err := changeset.ForRange(tx, spec.cs, lag.From, to+1, func(blockN uint64, k, _ []byte) error {
				agg.AddKey(spec.hist, k, blockN)
				return nil
			}); err != nil {
				return err
			}
		}
		prepared, err = agg.Prepare(tx)
		return err
	}); err != nil || !work {
		return 0, err
	}

	stale := false
	if err := b.db.Update(b.ctx, func(tx kv.RwTx) error {
		cur, ok, err := changeset.ReadHistoryLag(tx)
		if err != nil {
			return err
		}
		if !ok || cur.From != lag.From {
			stale = true // a re-import moved the range; prepare again
			return nil
		}
		if err := prepared.Apply(tx); err != nil {
			return err
		}
		if to >= cur.To {
			return changeset.DeleteHistoryLag(tx)
		}
		return changeset.WriteHistoryLag(tx, changeset.HistoryLag{From: to + 1, To: cur.To})
	}); err != nil {
		return 0, err
	}
	if stale {
		return 0, nil
	}
	return to - lag.From + 1, nil
}

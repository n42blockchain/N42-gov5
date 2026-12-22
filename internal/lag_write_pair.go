// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// envLagWritePair names the switch below.
const envLagWritePair = "N42_LAG_WRITE_PAIR"

// lagWritePair is N42_LAG_WRITE_PAIR=1 (default off; perf only, refused on a
// Profile-1 genesis and on chain id 94).
//
// At 652k transfers a block the ordered writer is busy 55 ms of a 57 ms
// period, 21 ms of it the commit and 18 ms of that its data sync. With the
// switch on, a writer that has put all of block N's rows and is about to
// commit looks for N+1's hand-off: when it is already waiting, N+1's rows go
// into the same MDBX transaction, which commits (and syncs) once.
//
// When. Right before N's commit, not at its start: N's rows never wait for
// anything of N+1, and the later the look, the more often N+1 is there. The
// writer never waits for a block: N+1 is taken only if its import stands in
// the hand-off's wait at that moment, with its state rows, log rows and
// frames all finished and good. Only the capture of its QMDB rows runs after
// the decision (it must: they extend N's staged flush, see
// qmdb.Tree.FlushToStaged, and with a pair decided the two flushes settle
// together). A third block is never taken. A pair whose dirty pages may pass
// MDBX's limit (twice N's volume) is not made, so pairing never makes a
// transaction spill.
//
// Atomic. One transaction holds both blocks' rows, QMDB rows, undo records,
// applied markers and folded canonical commits: a crash leaves both or
// neither. Any failure after the decision -- N+1's capture, its rows, the
// commit -- fails the transaction and with it both blocks, which is handled
// as one failed block is today: the tree is reloaded from the store and both
// blocks are queued again (recoverLagWrite). Neither is paired again until
// both are durable (lagWriter.pairHold), so a block that always fails cannot
// keep its parent from landing.
//
// What waits for N's commit today, and what holds it for both blocks:
//
//   - the imported hook (consensus: deferred canonical commits, a parked
//     leader view), LagStats, forgetAvailable: the notifier gets both jobs
//     after the transaction returned, N first;
//   - folded canonical commits (N42_CANON_FOLD), their in-memory head, frame
//     and index effects and their waiters: canonFoldSettle of N, then of
//     N+1, after it;
//   - block cache, total-difficulty cache, future-queue removal, the log
//     line: blockWrite.finish of N, then of N+1, after it;
//   - the QMDB flush cursor, the dead-row reclaims and the eviction of the
//     flushed window: at the next join, which waits for both; until then the
//     entries and twigs of both blocks stay in RAM;
//   - the ahead run's read transaction: released after it;
//   - waiters on a job's done channel (joins, shutdown, a run without a
//     post-state): both channels close last;
//   - the next hand-off (handWait): it joins N+1's job, so both;
//   - N+1's result from the write job (LagReady, the build, /e1/result):
//     N+1's hand-off used to return only after N's commit. Its job is hidden
//     (lagWriteJob.hidden) until the shared commit, unless
//     N42_LAG_RESULT_EARLY had it out before the hand-off, as today;
//   - N+2's execution used to start only once N was durable. It may now run
//     while the pair is in flight, so its executed hook (the early vote) and
//     its early result are held until the shared commit returned, and
//     dropped if it failed (lagPairInFlight).
//
// Ahead of the commit today, timing unchanged: N's own result
// (N42_LAG_GATE_APPLIED), N+1's early result and executed hook, the frames
// (durable in their own log before the commit) and the pending block and
// header reads.
//
// Inside the node, N+2's import reads what it needs of N from the pending
// job (its header reports N at depth 2: checkDeferredHeaderPending) and an
// ahead run layers N's post-state under N+1's. Readers of the store see the
// last commit, then both blocks: never one of the two.
var lagWritePair = os.Getenv(envLagWritePair) == "1"

// SetLagWritePairForTest switches N42_LAG_WRITE_PAIR and returns the restore.
func SetLagWritePairForTest(on bool) func() {
	prev := lagWritePair
	lagWritePair = on
	return func() { lagWritePair = prev }
}

var (
	// lagPairDecideForTest, when set, runs on the writer with N's rows put,
	// before it looks for N+1; false: commit N alone.
	lagPairDecideForTest func(number uint64) bool
	// lagPairBeforeCommitForTest, when set, runs with both blocks' rows put,
	// right before the shared commit; an error aborts the transaction.
	lagPairBeforeCommitForTest func(first, second uint64) error
)

// checkPerfLagWritePair refuses N42_LAG_WRITE_PAIR on a Profile-1 genesis or
// chain id 94 (same rule as checkPerfS2Config).
func checkPerfLagWritePair(config *params.ChainConfig) error {
	if !lagWritePair || config == nil {
		return nil
	}
	if config.IsProfile1() {
		return fmt.Errorf("%s is set on a Profile-1 genesis: perf-only switch refused", envLagWritePair)
	}
	if config.ChainID != nil && config.ChainID.Uint64() == 94 {
		return fmt.Errorf("%s is set on chain id 94: perf-only switch refused", envLagWritePair)
	}
	return nil
}

// startPerfLagWritePair logs the switch once at start.
func startPerfLagWritePair() {
	if lagWritePair {
		log.Warn("PERF: N42_LAG_WRITE_PAIR=1, two queued blocks share one commit — perf only")
	}
}

// lagPairStats counts, per process: transactions with two blocks, with one,
// and why a block was committed alone.
var lagPairStats struct {
	pairs, singles                           atomic.Uint64
	notQueued, prep, logs, frames, dirty     atomic.Uint64
	resultsHidden, hooksHeld, failedTogether atomic.Uint64
}

// LagWritePairStats returns the transactions that held two blocks and those
// that held one (durable ones, since start; counted with the switch on).
func LagWritePairStats() (pairs, singles uint64) {
	return lagPairStats.pairs.Load(), lagPairStats.singles.Load()
}

// lagPairOffer is a hand-off waiting for the write of first: its block is
// queued and may join first's transaction.
type lagPairOffer struct {
	first  *lagWriteJob
	prep   *stateWritePrep
	logs   *logsPrep
	frames *framesWrite
	// accept closes when the writer takes the block; the hand-off then
	// builds the job and sends it (it cannot fail in between).
	accept chan struct{}
	job    chan *lagWriteJob
}

// lagPairAwait offers blk to the write in flight (its parent's) and waits
// until that write takes it or is done. It returns the taken offer, or nil:
// the caller joins the write as without the switch. bc.lock held.
func (bc *BlockChain) lagPairAwait(prev *lagWriteJob, blk *block.Block, prep *stateWritePrep, logs *logsPrep, frames *framesWrite) *lagPairOffer {
	w := &bc.lagWrite
	n := blk.Number64().Uint64()
	if !lagWritePair || prev == nil || prev.first != nil || chanClosed(prev.done) ||
		n != prev.number+1 || blk.ParentHash() != prev.hash || n <= w.pairHold {
		return nil
	}
	o := &lagPairOffer{first: prev, prep: prep, logs: logs, frames: frames,
		accept: make(chan struct{}), job: make(chan *lagWriteJob, 1)}
	w.offer.Store(o)
	select {
	case <-o.accept:
		return o
	case <-prev.done:
		// The writer is past its look: nobody takes the offer any more.
		w.offer.Store(nil)
		return nil
	}
}

// lagPairTake is the writer's look for a queued child of j, with j's rows
// put into tx: the child's job when it joins the transaction, else nil.
func (bc *BlockChain) lagPairTake(j *lagWriteJob, tx kv.RwTx) *lagWriteJob {
	st := &lagPairStats
	if fn := lagPairDecideForTest; fn != nil && !fn(j.number) {
		return nil
	}
	o := bc.lagWrite.offer.Load()
	if o == nil || o.first != j {
		st.notQueued.Add(1)
		return nil
	}
	// Finished and good, each of them: nothing here is waited for.
	if o.prep != nil && (!chanClosed(o.prep.done) || o.prep.err != nil) {
		st.prep.Add(1)
		return nil
	}
	if o.logs != nil && (!chanClosed(o.logs.done) || o.logs.err != nil) {
		st.logs.Add(1)
		return nil
	}
	if o.frames != nil && (!chanClosed(o.frames.done) || o.frames.err != nil) {
		st.frames.Add(1)
		return nil
	}
	if d, ok := tx.(interface {
		SpaceDirty() (uint64, uint64, error)
	}); ok {
		if dirty, limit, err := d.SpaceDirty(); err != nil || (limit > 0 && 2*dirty > limit) {
			st.dirty.Add(1)
			return nil
		}
	}
	bc.lagWrite.offer.Store(nil)
	close(o.accept)
	return <-o.job
}

// pairedCommit is what one block of a shared transaction reports of it.
type pairedCommit struct {
	second   bool
	secondAt time.Time // when the second block was taken
	commit   time.Duration
	stats    mdbx.CommitStats
}

func (s *pairedCommit) isSecond() bool { return s != nil && s.second }

// pos is the block's place in the pair (0: written alone).
func (s *pairedCommit) pos() int {
	switch {
	case s == nil:
		return 0
	case s.second:
		return 2
	}
	return 1
}

// logFields are the "blockwrite phases" fields of the switch: the place in
// the pair and the counters since start (the first of them per transaction,
// the pn* ones why a block went alone).
func (s *pairedCommit) logFields() []interface{} {
	st := &lagPairStats
	return []interface{}{"pair", s.pos(), "pairs", st.pairs.Load(), "singles", st.singles.Load(),
		"pnQueue", st.notQueued.Load(), "pnPrep", st.prep.Load(), "pnLogs", st.logs.Load(),
		"pnFrames", st.frames.Load(), "pnDirty", st.dirty.Load()}
}

// writeBlockPairJob is writeBlockWithStateJob with the switch on: j's rows,
// then those of the block queued behind it if there is one, one commit, then
// everything that follows a commit for j and for the other.
func (bc *BlockChain) writeBlockPairJob(j *lagWriteJob) (WriteStatus, error) {
	w1, err := bc.prepareBlockWrite(j.blk, j.receipts, j.ibs, j.nopay, j)
	if err != nil {
		return NonStatTy, err
	}
	var w2 *blockWrite
	txErr := w1.update(func(tx kv.RwTx) error {
		if err := w1.body(tx); err != nil {
			return err
		}
		p := bc.lagPairTake(j, tx)
		if p == nil {
			return nil
		}
		j.second = p
		w1.shared = &pairedCommit{secondAt: time.Now()}
		p.mark(lwpStart)
		if canonFoldOn {
			// j's folds are drained; from here on p takes them.
			p.canonOpened = true
			bc.canonFoldOpen(p)
		}
		w, err := bc.prepareBlockWrite(p.blk, p.receipts, p.ibs, p.nopay, p)
		if err != nil {
			return fmt.Errorf("block %d, paired with %d: %w", p.number, j.number, err)
		}
		w.shared = &pairedCommit{second: true}
		w2 = w
		if err := w2.body(tx); err != nil {
			return fmt.Errorf("block %d, paired with %d: %w", p.number, j.number, err)
		}
		if fn := lagPairBeforeCommitForTest; fn != nil {
			return fn(j.number, p.number)
		}
		return nil
	})
	if txErr == nil {
		if w2 != nil {
			lagPairStats.pairs.Add(1)
			w2.shared.commit = time.Since(w2.bodyEnd)
			w2.shared.stats = *w2.stats
			w1.shared.stats = *w2.stats
		} else {
			lagPairStats.singles.Add(1)
		}
	} else if j.second != nil {
		lagPairStats.failedTogether.Add(1)
	}
	status, err := w1.finish(txErr)
	if w2 != nil {
		if _, err2 := w2.finish(txErr); err == nil {
			err = err2
		}
	}
	return status, err
}

// lagPairInFlight returns the second block's job while the write in flight
// is a pair that is not durable yet, else nil (bc.lock held). What today
// waits for the first block's commit waits for its done channel.
func (bc *BlockChain) lagPairInFlight() *lagWriteJob {
	j := bc.lagWrite.inflight
	if j == nil || j.first == nil || j.durable() {
		return nil
	}
	return j
}

// earlyResultOut reports whether hash's result is out already, published
// before its hand-off (N42_LAG_RESULT_EARLY).
func (bc *BlockChain) earlyResultOut(hash types.Hash) bool {
	e := bc.lagWrite.early.Load()
	if !lagResultEarlyOn || e == nil || e.hash != hash {
		return false
	}
	_, ok := e.result()
	return ok
}

// durable reports whether the write finished and succeeded.
func (j *lagWriteJob) durable() bool { return chanClosed(j.done) && j.err == nil }

// executedResult is the result j's write stores, from memory; it waits for
// the receipts part.
func (j *lagWriteJob) executedResult(config *params.ChainConfig) (rawdb.ExecutedResult, bool) {
	if !j.execRootOK {
		return rawdb.ExecutedResult{}, false
	}
	if r, ok := j.future.resultFor(j.hash, j.execRoot, j.receipts); ok {
		return r, true
	}
	return ExecutedResultFor(config, j.number, j.execRoot, j.receipts), true
}

// checkDeferredHeaderPending is checkDeferredHeader for an import that may
// run while a pair is in flight (bc.lock held): at depth 2 the header reports
// the pair's first block, whose header and result the store does not hold
// yet. They are the ones its write stores; if that write fails, this import
// fails at its hand-off with it.
func (bc *BlockChain) checkDeferredHeaderPending(tx kv.Getter, header, parent *block.Header) error {
	var first *lagWriteJob
	if j := bc.lagWrite.inflight; j != nil {
		first = j.first
	}
	if first == nil {
		return checkDeferredHeader(bc.chainConfig, tx, header, parent)
	}
	target, err := deferredTarget(header, parent, func(h types.Hash, n uint64) *block.Header {
		if h == first.hash && n == first.number {
			return first.hdr
		}
		return rawdb.ReadHeader(tx, h, n)
	})
	if err != nil {
		return err
	}
	if target.Hash() != first.hash {
		return checkDeferredHeader(bc.chainConfig, tx, header, parent)
	}
	want, ok := first.executedResult(bc.chainConfig)
	if !ok {
		return fmt.Errorf("%w: block %d in flight has no computed root", ErrDeferredResultUnknown, first.number)
	}
	if err := compareDeferredResult(header, want); err != nil {
		if target != parent {
			reportLaggedEquivocation(header, target, err)
		}
		return err
	}
	return nil
}

// pairPost returns the post-state of the first block of the pair j is the
// second of: an ahead run layers it under j's. It is nil when j is not one,
// or when that block published none -- then the write is waited for and the
// store holds it.
func (j *lagWriteJob) pairPost() *state.PostState {
	if j.first == nil {
		return nil
	}
	if j.first.post == nil {
		<-j.first.done
	}
	return j.first.post
}

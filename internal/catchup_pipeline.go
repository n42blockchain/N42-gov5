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

package internal

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/layered"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// Range catch-up pipelining at depth 1 (docs/CATCHUP_PIPELINE_DESIGN.md, 2a):
// while block N's write transaction runs on a writer goroutine, block N+1 is
// verified, executed and rooted on the importing goroutine.
//
// Rules (ported from the lag executor's ordered writer on qs/5m-int,
// internal/lag_writer.go, adapted to a call that holds bc.lock throughout):
//
//   - Scope: only InsertChainCatchUpPipelined, which the sync layer calls for
//     anchor-gated range runs (enforce mode) with --sync.catchup-pipeline
//     set. It holds bc.lock for the whole call and drains before returning,
//     so no other import, leader write, unwind or peel ever sees a write in
//     flight; HasBlock / GetBlock / the applied marker stay durable-only. The
//     in-flight block's header and executed result reach the child's import
//     explicitly (pipeHeaderReader, importParent).
//   - One write in flight. The hand-off of N+1 joins N's write first.
//   - Memory first: the QMDB tree holds N's appends when N+1 executes; N+1
//     reads the store through a read transaction plus N's post-state
//     snapshot (state.PostState) layered on it, exactly as the miner's
//     chained build reads an unwritten parent.
//   - Capture order (r95a): N's QMDB rows are captured (FlushTo into a row
//     buffer), with its undo record and root, only after N-1's write
//     committed and N-1's flushed window was adopted and evicted: the tree
//     has one staged flush cursor and one staged dead-row list.
//   - Imported = durable (AM35): no early executed hook fires on this path;
//     onDurable(i) is called only after block i's transaction committed, in
//     block order. The sync layer turns it into NotifyBlockImported.
//   - Failure: a failed write N discards N+1, reloads the tree from the store
//     and returns N's error (sync retries). A failed execution of N+1 while
//     N is in flight joins N (durable, notified), peels N+1's appends and
//     hands N+1 to the serial path, which reports it exactly as before.
//     Anything unusual -- a header that does not verify here, a known or
//     applied block, a parent that is not the in-flight block, a tree that is
//     not at the in-flight block -- drains and hands the rest of the range to
//     the serial path (ErrCatchUpPipeFallback).
//   - Crash: every block is still one MDBX transaction; a crash leaves the
//     store at the last committed block, and restart reloads the tree.

// ErrCatchUpPipeFallback: the pipelined call stopped (everything it imported
// is durable and was reported through onDurable); the caller imports the
// remaining blocks serially, starting at the returned index.
var ErrCatchUpPipeFallback = errors.New("catch-up pipeline: continue on the serial path")

// catchUpPipeLayered counts blocks that executed on a layered post-state of
// their in-flight parent (since start): the overlap the pipeline exists for.
var catchUpPipeLayered atomic.Uint64

// catchUpPipeBeforeCommitForTest, when set, runs at the end of a pipelined
// block's write transaction (tests: an error fails the write, a sleep holds
// it open for a kill).
var catchUpPipeBeforeCommitForTest func(number uint64) error

// catchUpPipeBlockWrittenForTest, when set, runs after each block of a batch
// was written into the batch transaction (tests: kill points inside a batch).
var catchUpPipeBlockWrittenForTest func(number uint64)

// SetCatchUpPipeline switches range catch-up pipelining (the
// --sync.catchup-pipeline flag; off by default).
func (bc *BlockChain) SetCatchUpPipeline(on bool) {
	bc.catchUpPipe.Store(on)
	if on {
		log.Info("range catch-up pipelining enabled (--sync.catchup-pipeline): anchor-gated range runs write block N while N+1 executes")
	}
}

// CatchUpPipelineEnabled reports whether range catch-up pipelining is on.
func (bc *BlockChain) CatchUpPipelineEnabled() bool { return bc.catchUpPipe.Load() }

// qmdbFlushRows captures a FlushTo for replay into a later transaction. The
// tree hands every row fresh slices, so they are kept, not copied. (Ported
// verbatim from qs/5m-int internal/lag_writer.go.)
type qmdbFlushRows struct {
	rows []qmdb.FlushRow
}

func (f *qmdbFlushRows) Put(table string, key, value []byte) error {
	f.rows = append(f.rows, qmdb.FlushRow{Table: table, Key: key, Value: value})
	return nil
}

func (f *qmdbFlushRows) Delete(table string, key []byte) error {
	f.rows = append(f.rows, qmdb.FlushRow{Table: table, Key: key, Del: true})
	return nil
}

// GrowRows implements qmdb.BulkSink.
func (f *qmdbFlushRows) GrowRows(n, spare int) ([]qmdb.FlushRow, error) {
	at := len(f.rows)
	if cap(f.rows)-at < n {
		f.rows = slices.Grow(f.rows, n+spare)
	}
	f.rows = f.rows[:at+n]
	return f.rows[at:], nil
}

// replay writes the captured rows into tx, in capture order.
func (f *qmdbFlushRows) replay(tx kv.RwTx) error {
	to, finish := qmdb.ReplaySink(tx)
	if err := f.replayInto(to); err != nil {
		return err
	}
	return finish()
}

func (f *qmdbFlushRows) replayInto(to qmdb.PutDeleter) error {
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
	return nil
}

var _ qmdb.BulkSink = (*qmdbFlushRows)(nil)

// catchUpPipeUsable reports whether this chain's block write can be split
// into a captured QMDB flush and a transaction on another goroutine: a native
// QMDB chain whose commitment persists through the flush rows alone, under
// the commit-only canonical rule (the write moves no head), with none of the
// other commitments, caches, snapshot trees, history journals or chain reads
// during execution that a write or an execution would otherwise touch.
// (qs/5m-int lagWriteUsable, plus the read-path conditions of main.)
func (bc *BlockChain) catchUpPipeUsable() bool {
	rc := bc.qmdbRootComputer
	if !bc.qmdbEnabled || rc == nil || bc.ChainDB == nil || bc.engine == nil {
		return false
	}
	// Depth 1 only, on blocks that carry their transactions: at depth k a
	// header reports an older block than the in-flight parent, and a frame
	// body is resolved and written through the frame store.
	if block.LagMode() || FrameBlocksEnabled() || bc.E1Light() {
		return false
	}
	if !bc.canonicalByCommitOnly() || bc.jmtEnabled || bc.bmtEnabled || bc.verkleEnabled || bc.mptEnabled ||
		bc.ltHashEnabled || bc.snapshotTree != nil || bc.zkProving || bc.zkRequireProof || bc.prefetchEnabled {
		return false
	}
	if bc.rootComputer != nil && bc.jmtForBlockProcessing {
		return false
	}
	if layered.ExtractCache(bc.ChainDB) != nil {
		return false
	}
	// Execution must read the store plus the layered post-state only: not
	// the live tree (it holds the in-flight block already, and the reader is
	// not layered for it).
	if commitment.QMDBStateReadMode() != commitment.QMDBReadOff {
		return false
	}
	if bc.qmdbHistoryActive.Load() {
		return false
	}
	// APoS rewards read the chain (deposits, unpaid rewards) through bc
	// during Finalize, which would miss the in-flight block. Profile 1 has
	// no APoS config.
	if cfg := bc.chainConfig; cfg != nil && cfg.Apos != nil && cfg.BeijingBlock != nil {
		return false
	}
	if _, ok := bc.validator.(*BlockValidator); !ok {
		return false
	}
	return rc.FlushPersistsAll()
}

// catchUpPipeMaxBatch bounds --sync.catchup-pipeline-batch: K post-states,
// receipts and bodies stay in memory until their transaction commits.
const catchUpPipeMaxBatch = 64

// SetCatchUpPipelineBatch sets how many pipelined blocks one write
// transaction carries (2b); values below 1 mean 1.
func (bc *BlockChain) SetCatchUpPipelineBatch(k int) {
	if k < 1 {
		k = 1
	}
	if k > catchUpPipeMaxBatch {
		k = catchUpPipeMaxBatch
	}
	bc.catchUpPipeBatch.Store(int32(k))
	if k > 1 {
		log.Info("range catch-up pipelining writes several blocks per transaction (--sync.catchup-pipeline-batch)", "blocks", k)
	}
}

// SetCatchUpCoalesceCommit switches the coalesced canonical commit of
// pipelined catch-up (2c, --sync.catchup-coalesce-commit): the import notices
// of one batch canonicalize once, through the newest block's header QC.
func (bc *BlockChain) SetCatchUpCoalesceCommit(on bool) {
	bc.catchUpCoalesce.Store(on)
	if on {
		log.Info("range catch-up coalesces the canonical commits of a batch (--sync.catchup-coalesce-commit)")
	}
}

// CatchUpCoalesceCommitEnabled reports whether 2c is on.
func (bc *BlockChain) CatchUpCoalesceCommitEnabled() bool { return bc.catchUpCoalesce.Load() }

func (bc *BlockChain) catchUpPipeBatchSize() int {
	if k := int(bc.catchUpPipeBatch.Load()); k > 1 {
		return k
	}
	return 1
}

// pipeJob is one executed, rooted block waiting for (or in) a write.
type pipeJob struct {
	index    int // in the call's chain
	blk      *block.Block
	hdr      *block.Header
	hash     types.Hash
	number   uint64
	receipts block.Receipts
	ibs      *state.IntraBlockState
	nopay    map[types.Address]*uint256.Int
	usedGas  uint64
	post     *state.PostState
	root     types.Hash // the live tree's root right after this block
	pw       pipeWrite
}

// pipeBatch is one write transaction: K consecutive blocks, one captured
// QMDB flush (taken when the batch was sealed, after the previous batch's
// write committed and its window was adopted and evicted: r95a).
type pipeBatch struct {
	jobs  []*pipeJob
	flush qmdbFlushRows

	done   chan struct{}
	err    error
	dWrite time.Duration
}

func (b *pipeBatch) last() *pipeJob { return b.jobs[len(b.jobs)-1] }

// pipeHeaderReader is the chain as the consensus engine's header check sees
// it during a pipelined call: the blocks not yet written (in flight or
// waiting in the open batch) are visible by hash, everything else is the
// store.
type pipeHeaderReader struct {
	*BlockChain
	unwritten map[types.Hash]*pipeJob
}

func (r pipeHeaderReader) GetHeader(h types.Hash, number *uint256.Int) block.IHeader {
	if j, ok := r.unwritten[h]; ok && number != nil && number.Uint64() == j.number {
		return j.hdr
	}
	return r.BlockChain.GetHeader(h, number)
}

func (r pipeHeaderReader) GetHeaderByHash(h types.Hash) (block.IHeader, error) {
	if j, ok := r.unwritten[h]; ok {
		return j.hdr, nil
	}
	return r.BlockChain.GetHeaderByHash(h)
}

// catchUpPipe is the state of one pipelined call (bc.lock held).
type catchUpPipe struct {
	bc        *BlockChain
	onDurable func(i int)
	k         int
	pending   *pipeBatch // the write in flight
	open      []*pipeJob // executed and rooted, not handed to a writer yet
	durable   int        // blocks [0, durable) are written and reported

	unwritten map[types.Hash]*pipeJob // pending + open, by hash
	joinWait  time.Duration
}

// lastUnwritten is the newest block executed but not yet durable.
func (p *catchUpPipe) lastUnwritten() *pipeJob {
	if len(p.open) > 0 {
		return p.open[len(p.open)-1]
	}
	if p.pending != nil {
		return p.pending.last()
	}
	return nil
}

// InsertChainCatchUpPipelined imports a contiguous range of anchor-gated
// catch-up blocks with each write overlapping the next blocks' execution
// (one block per transaction, or --sync.catchup-pipeline-batch blocks).
// onDurable(i) is called, in order, once block i is durable; it runs on the
// importing goroutine with bc.lock held and must not block on the chain
// (the sync layer queues the engine notice). It returns how many blocks are
// durable. ErrCatchUpPipeFallback means the caller continues serially at that
// index; any other error is the serial path's (or a failed write's).
func (bc *BlockChain) InsertChainCatchUpPipelined(chain []block.IBlock, authorized bool, onDurable func(i int)) (int, error) {
	if len(chain) == 0 {
		return 0, nil
	}
	for i := 1; i < len(chain); i++ {
		blk, prev := chain[i], chain[i-1]
		if blk.Number64().Uint64() != prev.Number64().Uint64()+1 || blk.ParentHash() != prev.Hash() {
			return 0, fmt.Errorf("non contiguous insert: item %d is #%d, item %d is #%d", i-1, prev.Number64().Uint64(), i, blk.Number64().Uint64())
		}
	}
	bc.lock.Lock()
	defer bc.lock.Unlock()
	// The ordered writer's block (lag_writer.go) first: from here on this call
	// owns the tree's one staged flush cursor.
	if err := bc.joinLagWrite(); err != nil {
		return 0, err
	}
	if err := bc.catchUpPipeReloadBarrier(); err != nil {
		return 0, err
	}
	if bc.insertStopped() || !bc.catchUpPipeUsable() {
		return 0, ErrCatchUpPipeFallback
	}
	p := &catchUpPipe{bc: bc, onDurable: onDurable, k: bc.catchUpPipeBatchSize(),
		unwritten: make(map[types.Hash]*pipeJob)}
	for i := range chain {
		fallback, err := p.importOne(i, chain[i], authorized)
		if err != nil || fallback {
			if derr := p.drain(); derr != nil {
				return p.durable, derr
			}
			if err != nil {
				return p.durable, err
			}
			// Every block before p.durable is durable and reported; the
			// serial path continues there (before i only when a failed
			// peel discarded unwritten blocks).
			return p.durable, ErrCatchUpPipeFallback
		}
	}
	if err := p.drain(); err != nil {
		return p.durable, err
	}
	return p.durable, nil
}

// drain writes the open batch and waits for every write.
func (p *catchUpPipe) drain() error {
	if err := p.seal(); err != nil {
		return err
	}
	return p.join()
}

// seal hands the open batch to a writer: the previous batch is joined
// first, so the flush is captured from the adopted cursor (r95a).
func (p *catchUpPipe) seal() error {
	if len(p.open) == 0 {
		return nil
	}
	if err := p.join(); err != nil {
		return err
	}
	rc := p.bc.qmdbRootComputer
	b := &pipeBatch{jobs: p.open, done: make(chan struct{})}
	if err := p.bc.flushQMDBThroughFreshView(&b.flush); err != nil {
		rc.AbortFlushed()
		p.discardOpen()
		if rerr := p.bc.reloadQMDBTreeFromStore(); rerr != nil {
			p.bc.catchUpPipeReloadBad.Store(true)
		}
		return fmt.Errorf("catch-up pipeline: capturing QMDB rows of blocks %d-%d: %w",
			b.jobs[0].number, b.last().number, err)
	}
	p.open = nil
	p.pending = b
	go p.bc.runPipeWrite(b)
	return nil
}

// flushQMDBThroughFreshView captures the live tree's FlushTo into rows with
// the cold reader and leaf store pointed at a read tx opened NOW, after the
// previous batch's write committed. The tree's attached getter at this point
// is an import's read tx that is either already rolled back (drain after the
// last import) or older than the batch that seal just joined, so it cannot
// see the leaf blobs and rows that batch wrote; the dead-row reclaim inside
// FlushTo reads exactly those. Detached again before the view ends.
func (bc *BlockChain) flushQMDBThroughFreshView(rows *qmdbFlushRows) error {
	rc := bc.qmdbRootComputer
	return bc.ChainDB.View(bc.headWriteContext(), func(tx kv.Tx) error {
		rc.SetCold(tx)
		defer rc.SetCold(nil)
		_, err := rc.FlushTo(rows)
		return err
	})
}

func (p *catchUpPipe) discardOpen() {
	for _, j := range p.open {
		delete(p.unwritten, j.hash)
	}
	p.open = nil
}

// catchUpPipeReloadBarrier retries the tree reload a failed pipelined write
// left undone; until it succeeds no import may run on the tree.
func (bc *BlockChain) catchUpPipeReloadBarrier() error {
	if !bc.catchUpPipeReloadBad.Load() {
		return nil
	}
	if err := bc.reloadQMDBTreeFromStore(); err != nil {
		return fmt.Errorf("catch-up pipeline: QMDB tree reload still failing: %w", err)
	}
	bc.catchUpPipeReloadBad.Store(false)
	return nil
}

// reloadQMDBTreeFromStore rebuilds the live tree from the committed store
// and drops the read-through cache (qs/5m-int recoverLagWrite).
func (bc *BlockChain) reloadQMDBTreeFromStore() error {
	rc := bc.qmdbRootComputer
	if err := bc.ChainDB.Update(bc.headWriteContext(), func(tx kv.RwTx) error {
		rc.SetCold(tx)
		lerr := rc.LoadFrom(tx)
		rc.SetCold(nil)
		return lerr
	}); err != nil {
		return err
	}
	bc.clearReadThroughCache()
	return nil
}

// join waits for the write in flight and settles the live tree: on success
// the flushed window is adopted and evicted and every block of the batch
// reported durable, in order; on failure the tree (and the open blocks
// applied on it since) is reloaded from the store and the write's error
// returned.
func (p *catchUpPipe) join() error {
	b := p.pending
	if b == nil {
		return nil
	}
	t0 := time.Now()
	<-b.done
	p.joinWait += time.Since(t0)
	p.pending = nil
	bc := p.bc
	rc := bc.qmdbRootComputer
	first, last := b.jobs[0].number, b.last().number
	if b.err != nil {
		for _, j := range b.jobs {
			delete(p.unwritten, j.hash)
		}
		p.discardOpen()
		rc.AbortFlushed()
		rc.TakeUndo()
		if rerr := bc.reloadQMDBTreeFromStore(); rerr != nil {
			bc.catchUpPipeReloadBad.Store(true)
			log.Error("catch-up pipeline: reloading the QMDB tree after a failed write FAILED -- imports wait for a reload",
				"from", first, "to", last, "err", rerr)
			return fmt.Errorf("catch-up pipeline: blocks %d-%d not written (%w); tree reload failed: %v", first, last, b.err, rerr)
		}
		log.Warn("catch-up pipeline: block write failed; QMDB tree reloaded from the store", "from", first, "to", last, "err", b.err)
		return fmt.Errorf("catch-up pipeline: blocks %d-%d not written: %w", first, last, b.err)
	}
	rc.CommitFlushed()
	rc.EvictFlushed()
	for _, j := range b.jobs {
		// Only now is the block stored: the caches that answer HasBlock and
		// the td lookups may hold it.
		if bc.blockCache != nil {
			bc.blockCache.Add(j.hash, j.blk)
		}
		if j.pw.td != nil {
			bc.tdCache.Add(j.hash, j.pw.td)
		}
		delete(p.unwritten, j.hash)
		p.durable = j.index + 1
		if p.onDurable != nil {
			p.onDurable(j.index)
		}
	}
	return nil
}

// peelLast reverts the newest block's appends off the live tree (its undo
// is the tree's last; every earlier unwritten block's was taken). The staged
// flush of the batch in flight is left alone. On failure the open batch is
// discarded and, once the write in flight settled, the tree reloaded.
func (p *catchUpPipe) peelLast(n uint64) error {
	bc := p.bc
	rc := bc.qmdbRootComputer
	undo := rc.TakeUndo()
	if undo == nil {
		return nil
	}
	err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		rc.SetCold(tx)
		defer rc.SetCold(nil)
		return rc.ApplyUndo(undo)
	})
	if err == nil {
		return nil
	}
	log.Warn("catch-up pipeline: peeling a failed block's QMDB appends failed; reloading the tree", "number", n, "err", err)
	p.discardOpen()
	if jerr := p.join(); jerr != nil {
		return jerr
	}
	if rerr := bc.reloadQMDBTreeFromStore(); rerr != nil {
		bc.catchUpPipeReloadBad.Store(true)
		return fmt.Errorf("catch-up pipeline: tree reload after a failed peel at %d: %w", n, rerr)
	}
	return nil
}

// importOne verifies, executes and roots chain[i] and adds it to the open
// batch (sealing it when full). fallback reports that the block was not
// imported and the rest goes to the serial path.
func (p *catchUpPipe) importOne(i int, iblk block.IBlock, authorized bool) (fallback bool, err error) {
	bc := p.bc
	if bc.insertStopped() {
		return true, nil
	}
	tStart := time.Now()
	blk, ok := iblk.(*block.Block)
	if !ok || blk == nil {
		return true, nil
	}
	hdr, ok := blk.Header().(*block.Header)
	if !ok || hdr == nil || hdr.Number == nil || hdr.Number.Uint64() == 0 {
		return true, nil
	}
	n := hdr.Number.Uint64()
	hash := blk.Hash()
	last := p.lastUnwritten()

	// Header: the engine's check, with the unwritten ancestors visible.
	var reader consensus.ChainHeaderReader = bc
	if len(p.unwritten) > 0 {
		reader = pipeHeaderReader{BlockChain: bc, unwritten: p.unwritten}
	}
	if err := bc.engine.VerifyHeader(reader, hdr, true); err != nil {
		log.Debug("catch-up pipeline: header check failed, handing over to the serial path", "number", n, "err", err)
		return true, nil
	}
	dHdr := time.Since(tStart)

	// Body: content checks, then known/ancestor answered here.
	tBody := time.Now()
	if err := bc.validator.(*BlockValidator).ValidateBodyContent(blk); err != nil {
		return true, nil
	}
	if bc.HasBlockAndState(hash, n) {
		return true, nil
	}
	if last != nil {
		if blk.ParentHash() != last.hash {
			return true, nil
		}
	} else if !bc.HasBlock(blk.ParentHash(), n-1) {
		return true, nil
	}
	dBody := time.Since(tBody)
	if last != nil && len(last.nopay) > 0 {
		// The parent pays rewards into a table execution may read.
		if err := p.drain(); err != nil {
			return false, err
		}
		last = nil
	}
	if bc.HasAppliedBlock(hash, n) {
		return true, nil
	}

	// Alignment: nothing unwritten -> the serial path's checks; otherwise
	// the live tree must be exactly the newest unwritten block (qs/5m-int
	// lagWriteFastReady): no appends waiting to be peeled, the same root.
	tAlign := time.Now()
	rc := bc.qmdbRootComputer
	if last == nil {
		if uerr := bc.unwindForReimport(n, blk.ParentHash(), authorized); uerr != nil {
			return true, nil
		}
		bc.PeelDanglingQMDBAppends()
		if qerr := bc.ensureQMDBTreeAtParent(blk); qerr != nil {
			return true, nil
		}
	} else if rc.LastUndo() != nil || rc.Root() != last.root {
		log.Warn("catch-up pipeline: live tree is not at the newest unwritten block; draining", "number", n)
		return true, nil
	}
	dAlign := time.Since(tAlign)

	// Execution: the store as of the last committed block, plus the
	// post-states of the blocks it does not hold yet (newest first).
	roTx, err := bc.ChainDB.BeginRo(bc.ctx)
	if err != nil {
		return true, nil
	}
	defer roTx.Rollback()
	an, ahRaw, haveMarker, merr := rawdb.ReadQMDBApplied(roTx)
	ah := types.Hash(ahRaw)
	if merr != nil || !haveMarker {
		return true, nil
	}
	var layers []*state.PostState
	var parent *importParent
	if last == nil {
		if an != n-1 || ah != blk.ParentHash() {
			return true, nil
		}
	} else {
		parent = &importParent{hash: last.hash, hdr: last.hdr, result: last.pw.result}
		var unwritten []*pipeJob
		if p.pending != nil {
			first := p.pending.jobs[0]
			switch {
			case an == p.pending.last().number && ah == p.pending.last().hash:
				// Committed (not joined yet): the store has the batch.
			case an == first.number-1 && ah == first.hdr.ParentHash:
				unwritten = append(unwritten, p.pending.jobs...)
			default:
				log.Warn("catch-up pipeline: applied marker is neither the batch in flight nor its parent; draining",
					"number", n, "marker", an)
				return true, nil
			}
		} else if first := p.open[0]; an != first.number-1 || ah != first.hdr.ParentHash {
			log.Warn("catch-up pipeline: applied marker is not the open batch's parent; draining", "number", n, "marker", an)
			return true, nil
		}
		unwritten = append(unwritten, p.open...)
		for k := len(unwritten) - 1; k >= 0; k-- {
			layers = append(layers, unwritten[k].post)
		}
		if len(layers) > 0 {
			catchUpPipeLayered.Add(1)
		}
	}
	ibs, sreader := bc.importState(bc.ctx, bc.ChainDB, roTx, blk.Time(), layers)
	// Detach before the deferred Rollback ends roTx (defers run LIFO). A
	// later join's EvictFlushed then skips until the next import re-points
	// the tree; it evicts through the adopted cursor, so nothing is lost.
	defer rc.SetCold(nil)
	res, xerr := bc.executeImportBlock(roTx, ibs, sreader, state.NewNoopWriter(), blk, hdr, parent, nil)
	if xerr != nil {
		// The unwritten ancestors are fine: peel this block's appends, let
		// the caller write them (durable, reported), and the serial path
		// execute and classify this block as it always has.
		if err := p.peelLast(n); err != nil {
			return false, err
		}
		log.Debug("catch-up pipeline: execution failed, handing over to the serial path", "number", n, "err", xerr)
		return true, nil
	}
	tCap := time.Now()
	post := state.CapturePostState(ibs)
	var result rawdb.ExecutedResult
	if bc.chainConfig != nil && bc.chainConfig.IsDeferredExecution(hdr.Time) {
		if result, err = bc.executedResultForWrite(blk, hdr, ibs, res.receipts, &res.usedGas); err != nil {
			if perr := p.peelLast(n); perr != nil {
				return false, perr
			}
			return true, nil
		}
	}
	j := &pipeJob{index: i, blk: blk, hdr: hdr, hash: hash, number: n, receipts: res.receipts, ibs: ibs,
		nopay: res.nopay, usedGas: res.usedGas, post: post}
	j.pw.undo = rc.TakeUndo()
	if j.pw.undo == nil {
		j.pw.undo = &qmdb.BlockUndo{PrevNextSlot: rc.Tree().NextSlot()}
	}
	j.root = rc.Root()
	j.pw.result = result
	dCapture := time.Since(tCap)

	// Into the open batch; a full batch (or one whose last block pays
	// rewards the next block may read) goes to a writer, after the previous
	// write joined.
	tHand := time.Now()
	waited := p.joinWait
	p.open = append(p.open, j)
	p.unwritten[hash] = j
	if len(p.open) >= p.k || len(j.nopay) > 0 {
		if err := p.seal(); err != nil {
			return false, err
		}
	}
	dJoin := p.joinWait - waited
	dHand := time.Since(tHand) - dJoin

	fields := []interface{}{
		"n", n, "txs", len(blk.Transactions()), "gas", res.usedGas, "mode", "pipe",
		"hdr", dHdr, "body", dBody, "align", dAlign,
		"recov", res.phases.Recover, "prefetch", res.phases.Prefetch, "prep", res.phases.Prep,
		"exec", res.phases.Exec, "root", res.phases.Finalize,
		"setup", res.phases.Setup, "collect", res.phases.Collect,
		"proc", res.dProcess, "valid", res.dValidate,
		"capture", dCapture, "join", dJoin, "handoff", dHand, "layered", len(layers),
		"total", time.Since(tStart), "tMs", time.Now().UnixMilli(),
	}
	if time.Since(tStart) >= slowBlockThreshold {
		log.Info("blockimport phases", fields...)
	} else {
		log.Debug("blockimport phases", fields...)
	}
	return false, nil
}

// runPipeWrite is the writer goroutine of one batch: one transaction, each
// block written as the serial path writes it, in order, with the QMDB rows
// (replayed with the last block), undo records and executed results the
// import captured.
func (bc *BlockChain) runPipeWrite(b *pipeBatch) {
	t0 := time.Now()
	last := b.last()
	var dBlocks time.Duration
	b.err = bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		tb := time.Now()
		for _, j := range b.jobs {
			j.pw.tx = tx
			if j == last {
				j.pw.flush = b.flush
			}
			if _, err := bc.writeBlockWithStateMode(j.blk, j.receipts, j.ibs, j.nopay, &j.usedGas, &j.pw); err != nil {
				return err
			}
			j.pw.tx = nil
			if catchUpPipeBlockWrittenForTest != nil {
				catchUpPipeBlockWrittenForTest(j.number)
			}
		}
		dBlocks = time.Since(tb)
		if catchUpPipeBeforeCommitForTest != nil {
			return catchUpPipeBeforeCommitForTest(last.number)
		}
		return nil
	})
	b.dWrite = time.Since(t0)
	if b.err == nil {
		per := b.dWrite / time.Duration(len(b.jobs))
		for range b.jobs {
			blockWriteTimer.Observe(float64(per))
		}
		fields := []interface{}{"from", b.jobs[0].number, "to", last.number, "blocks", len(b.jobs),
			"rows", len(b.flush.rows), "blocksIn", dBlocks, "commit", b.dWrite - dBlocks, "total", b.dWrite}
		if b.dWrite >= slowBlockThreshold {
			log.Info("blockwrite batch", fields...)
		} else {
			log.Debug("blockwrite batch", fields...)
		}
	}
	close(b.done)
}

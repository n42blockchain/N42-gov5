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
	rows []qmdbFlushRow
}

type qmdbFlushRow struct {
	table      string
	key, value []byte
	del        bool
}

func (f *qmdbFlushRows) Put(table string, key, value []byte) error {
	f.rows = append(f.rows, qmdbFlushRow{table: table, key: key, value: value})
	return nil
}

func (f *qmdbFlushRows) Delete(table string, key []byte) error {
	f.rows = append(f.rows, qmdbFlushRow{table: table, key: key, del: true})
	return nil
}

// replay writes the captured rows into tx, in capture order.
func (f *qmdbFlushRows) replay(tx kv.RwTx) error {
	for _, r := range f.rows {
		var err error
		if r.del {
			err = tx.Delete(r.table, r.key)
		} else {
			err = tx.Put(r.table, r.key, r.value)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

var _ qmdb.Putter = (*qmdbFlushRows)(nil)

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

// pipeJob is one block handed to the writer goroutine.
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
	root     types.Hash // the live tree's root at the hand-off
	pw       pipeWrite

	done   chan struct{}
	err    error
	dWrite time.Duration
}

// pipeHeaderReader is the chain as the consensus engine's header check sees
// it during a pipelined call: the block whose write is in flight is visible
// by hash (its child's parent lookups), everything else is the store.
type pipeHeaderReader struct {
	*BlockChain
	p *pipeJob
}

func (r pipeHeaderReader) GetHeader(h types.Hash, number *uint256.Int) block.IHeader {
	if r.p != nil && h == r.p.hash && number != nil && number.Uint64() == r.p.number {
		return r.p.hdr
	}
	return r.BlockChain.GetHeader(h, number)
}

func (r pipeHeaderReader) GetHeaderByHash(h types.Hash) (block.IHeader, error) {
	if r.p != nil && h == r.p.hash {
		return r.p.hdr, nil
	}
	return r.BlockChain.GetHeaderByHash(h)
}

// catchUpPipe is the state of one pipelined call (bc.lock held).
type catchUpPipe struct {
	bc        *BlockChain
	onDurable func(i int)
	pending   *pipeJob
	durable   int // blocks [0, durable) are written and reported

	// observability
	joinWait time.Duration
}

// InsertChainCatchUpPipelined imports a contiguous range of anchor-gated
// catch-up blocks with block N's write overlapping block N+1's execution.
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
	if err := bc.catchUpPipeReloadBarrier(); err != nil {
		return 0, err
	}
	if bc.insertStopped() || !bc.catchUpPipeUsable() {
		return 0, ErrCatchUpPipeFallback
	}
	p := &catchUpPipe{bc: bc, onDurable: onDurable}
	for i := range chain {
		fallback, err := p.importOne(i, chain[i], authorized)
		if err != nil || fallback {
			if derr := p.join(); derr != nil {
				return p.durable, derr
			}
			if err != nil {
				return p.durable, err
			}
			if p.durable != i {
				// Every block before i is durable; i itself was not written.
				return p.durable, fmt.Errorf("catch-up pipeline: %d durable at fallback index %d", p.durable, i)
			}
			return p.durable, ErrCatchUpPipeFallback
		}
	}
	if err := p.join(); err != nil {
		return p.durable, err
	}
	return p.durable, nil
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
// the flushed window is adopted and evicted and the block reported durable;
// on failure the tree (and the child applied on it since) is reloaded from
// the store and the write's error returned.
func (p *catchUpPipe) join() error {
	j := p.pending
	if j == nil {
		return nil
	}
	t0 := time.Now()
	<-j.done
	p.joinWait = time.Since(t0)
	p.pending = nil
	bc := p.bc
	rc := bc.qmdbRootComputer
	if j.err != nil {
		rc.AbortFlushed()
		rc.TakeUndo()
		if rerr := bc.reloadQMDBTreeFromStore(); rerr != nil {
			bc.catchUpPipeReloadBad.Store(true)
			log.Error("catch-up pipeline: reloading the QMDB tree after a failed write FAILED -- imports wait for a reload",
				"number", j.number, "err", rerr)
			return fmt.Errorf("catch-up pipeline: block %d not written (%w); tree reload failed: %v", j.number, j.err, rerr)
		}
		log.Warn("catch-up pipeline: block write failed; QMDB tree reloaded from the store", "number", j.number, "err", j.err)
		return fmt.Errorf("catch-up pipeline: block %d not written: %w", j.number, j.err)
	}
	rc.CommitFlushed()
	rc.EvictFlushed()
	p.durable = j.index + 1
	if p.onDurable != nil {
		p.onDurable(j.index)
	}
	return nil
}

// importOne verifies, executes and hands off chain[i]. fallback reports that
// the block was not imported and the rest goes to the serial path.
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
	pj := p.pending

	// Header: the engine's check, with the in-flight parent visible.
	var reader consensus.ChainHeaderReader = bc
	if pj != nil {
		reader = pipeHeaderReader{BlockChain: bc, p: pj}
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
	if pj != nil {
		if blk.ParentHash() != pj.hash {
			return true, nil
		}
	} else if !bc.HasBlock(blk.ParentHash(), n-1) {
		return true, nil
	}
	dBody := time.Since(tBody)
	if pj != nil && len(pj.nopay) > 0 {
		// The parent pays rewards into a table execution may read.
		if err := p.join(); err != nil {
			return false, err
		}
		pj = nil
	}
	if bc.HasAppliedBlock(hash, n) {
		return true, nil
	}

	// Alignment: nothing in flight -> the serial path's checks; in flight ->
	// the live tree must be exactly the in-flight block (qs/5m-int
	// lagWriteFastReady): no appends waiting to be peeled, the same root.
	tAlign := time.Now()
	rc := bc.qmdbRootComputer
	if pj == nil {
		if uerr := bc.unwindForReimport(n, blk.ParentHash(), authorized); uerr != nil {
			return true, nil
		}
		bc.PeelDanglingQMDBAppends()
		if qerr := bc.ensureQMDBTreeAtParent(blk); qerr != nil {
			return true, nil
		}
	} else if rc.LastUndo() != nil || rc.Root() != pj.root {
		log.Warn("catch-up pipeline: live tree is not at the in-flight block; draining", "number", n)
		return true, nil
	}
	dAlign := time.Since(tAlign)

	// Execution: the store as of the last committed block, plus the
	// in-flight block's post-state when the store does not hold it yet.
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
	if pj == nil {
		if an != n-1 || ah != blk.ParentHash() {
			return true, nil
		}
	} else {
		parent = &importParent{hash: pj.hash, hdr: pj.hdr, result: pj.pw.result}
		switch {
		case an == pj.number && ah == pj.hash:
			// Already committed (not joined yet): the store has it.
		case an == pj.number-1 && ah == pj.hdr.ParentHash:
			layers = []*state.PostState{pj.post}
			catchUpPipeLayered.Add(1)
		default:
			log.Warn("catch-up pipeline: applied marker is neither the in-flight block nor its parent; draining",
				"number", n, "marker", an)
			return true, nil
		}
	}
	ibs, sreader := bc.importState(bc.ctx, bc.ChainDB, roTx, blk.Time(), layers)
	res, xerr := bc.executeImportBlock(roTx, ibs, sreader, state.NewNoopWriter(), blk, hdr, parent)
	if xerr != nil {
		// The in-flight parent is fine: make it durable and report it, then
		// peel this block's appends (its undo is the tree's last) and let the
		// serial path execute and classify it as it always has.
		if err := p.join(); err != nil {
			return false, err
		}
		bc.revertUncommittedQMDBAppends(n)
		log.Debug("catch-up pipeline: execution failed, handing over to the serial path", "number", n, "err", xerr)
		return true, nil
	}
	tCap := time.Now()
	post := state.CapturePostState(ibs)
	var result rawdb.ExecutedResult
	if bc.chainConfig != nil && bc.chainConfig.IsDeferredExecution(hdr.Time) {
		if result, err = bc.executedResultForWrite(blk, hdr, ibs, res.receipts, &res.usedGas); err != nil {
			if jerr := p.join(); jerr != nil {
				return false, jerr
			}
			bc.revertUncommittedQMDBAppends(n)
			return true, nil
		}
	}
	dCapture := time.Since(tCap)

	// Hand-off: join the previous write, then capture this block's rows
	// from the adopted cursor (r95a), and start its write.
	tJoin := time.Now()
	if err := p.join(); err != nil {
		return false, err
	}
	dJoin := time.Since(tJoin)
	tHand := time.Now()
	j := &pipeJob{index: i, blk: blk, hdr: hdr, hash: hash, number: n, receipts: res.receipts, ibs: ibs,
		nopay: res.nopay, usedGas: res.usedGas, post: post, done: make(chan struct{})}
	if _, err := rc.FlushTo(&j.pw.flush); err != nil {
		rc.AbortFlushed()
		bc.revertUncommittedQMDBAppends(n)
		return false, fmt.Errorf("catch-up pipeline: capturing QMDB rows of block %d: %w", n, err)
	}
	j.pw.undo = rc.TakeUndo()
	if j.pw.undo == nil {
		j.pw.undo = &qmdb.BlockUndo{PrevNextSlot: rc.Tree().NextSlot()}
	}
	j.root = rc.Root()
	j.pw.result = result
	j.pw.beforeCommit = catchUpPipeBeforeCommitForTest
	p.pending = j
	go bc.runPipeWrite(j)
	dHand := time.Since(tHand)

	fields := []interface{}{
		"n", n, "txs", len(blk.Transactions()), "gas", res.usedGas, "mode", "pipe",
		"hdr", dHdr, "body", dBody, "align", dAlign,
		"recov", res.phases.Recover, "prefetch", res.phases.Prefetch, "prep", res.phases.Prep,
		"exec", res.phases.Exec, "root", res.phases.Finalize,
		"setup", res.phases.Setup, "collect", res.phases.Collect,
		"proc", res.dProcess, "valid", res.dValidate,
		"capture", dCapture, "join", dJoin, "handoff", dHand, "layered", len(layers) > 0,
		"total", time.Since(tStart), "tMs", time.Now().UnixMilli(),
	}
	if time.Since(tStart) >= slowBlockThreshold {
		log.Info("blockimport phases", fields...)
	} else {
		log.Debug("blockimport phases", fields...)
	}
	return false, nil
}

// runPipeWrite is the writer goroutine of one block: the serial path's
// write, with the QMDB rows, undo record and executed result the hand-off
// captured.
func (bc *BlockChain) runPipeWrite(j *pipeJob) {
	t0 := time.Now()
	_, j.err = bc.writeBlockWithStateMode(j.blk, j.receipts, j.ibs, j.nopay, &j.usedGas, &j.pw)
	j.dWrite = time.Since(t0)
	if j.err == nil {
		blockWriteTimer.Observe(float64(j.dWrite))
	}
	close(j.done)
}

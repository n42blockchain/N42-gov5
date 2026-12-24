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
// BlockChain write helpers. Persists headers, bodies, receipts,
// state and canonical mappings through rawdb, promotes the chain
// head pointer under the insert lock and coordinates flushes with
// the freezer. Complements the read helpers in blockchain_reader.go.

package internal

// This file contains all block/state write methods for BlockChain.
// Read-only methods are in blockchain_reader.go.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/exex"
	nodeMetrics "github.com/n42blockchain/N42/internal/metrics"
	"github.com/n42blockchain/N42/internal/tracing"
	bmtstore "github.com/n42blockchain/N42/lib/bmt/store"
	"github.com/n42blockchain/N42/lib/jmt"
	jmtstore "github.com/n42blockchain/N42/lib/jmt/store"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/layered"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/lthash"
	"github.com/n42blockchain/N42/lib/qmdb"
	verklestore "github.com/n42blockchain/N42/lib/verkle/store"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	statesnapshot "github.com/n42blockchain/N42/modules/state/snapshot"
)

// WriteBlockWithoutState persists a block without writing its state.
func (bc *BlockChain) WriteBlockWithoutState(blk block.IBlock) error {
	if bc.insertStopped() {
		return errInsertionInterrupted
	}
	concreteBlock, err := requireConcreteBlock(blk, "unexpected block type")
	if err != nil {
		return err
	}
	if _, err := requireBlockNumber(concreteBlock, "block number unavailable"); err != nil {
		return err
	}
	if err := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		return rawdb.WriteBlock(tx, concreteBlock)
	}); err != nil {
		return err
	}
	bc.framesPersisted(concreteBlock)
	return nil
}

// writeBlockWithTd writes a block along with its total difficulty to the database.
// Used during sidechain insertion to ensure td is available for ReorgNeeded checks.
func (bc *BlockChain) writeBlockWithTd(blk block.IBlock, td *uint256.Int) error {
	if bc.insertStopped() {
		return errInsertionInterrupted
	}
	concreteBlock, err := requireConcreteBlock(blk, "unexpected block type")
	if err != nil {
		return err
	}
	blockNumber, err := requireBlockNumber(concreteBlock, "block number unavailable")
	if err != nil {
		return err
	}
	if err := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		if err := rawdb.WriteBlock(tx, concreteBlock); err != nil {
			return err
		}
		return rawdb.WriteTd(tx, blk.Hash(), blockNumber.Uint64(), td)
	}); err != nil {
		return err
	}
	bc.framesPersisted(concreteBlock)
	bc.tdCache.Add(blk.Hash(), td)
	return nil
}

// WriteBlockWithState writes a block, its receipts, and state to the database (public API).
func (bc *BlockChain) WriteBlockWithState(blk block.IBlock, receipts []*block.Receipt, ibs interface{}, nopay map[types.Address]*uint256.Int) error {
	bc.lock.Lock()
	defer bc.lock.Unlock()

	stateDB, ok := ibs.(*state.IntraBlockState)
	if !ok {
		return errors.New("WriteBlockWithState: ibs must be *state.IntraBlockState")
	}
	_, err := bc.writeBlockWithState(blk, receipts, stateDB, nopay, nil)
	if err != nil && bc.qmdbEnabled {
		// The leader path replays the sealed dirty set onto the LIVE tree
		// inside writeBlockWithState; a failure after that replay (e.g. the
		// reproduce-sealed-root guard) rolls the tx back but leaves the
		// replayed appends and their undo dangling on the in-memory tree.
		// Peel them here, while this lock still serializes the tree —
		// leaving them for the next import's peel is how a later view found
		// a stale (and once, poisoned) undo record (observed live). No-op
		// when the failure happened before the replay (TakeUndo is nil).
		bc.revertUncommittedQMDBAppends(blk.Number64().Uint64())
	}
	return err
}

// checkQMDBLeaderSealParent rejects a speculative leader seal whose parent is
// no longer the live QMDB applied head. This must run before any append-only
// table writes: after a slow build, a competing proposal can be imported and
// committed at the same height, leaving receipt/log cursors ahead of the stale
// candidate. Letting AppendReceipts discover that race surfaces a misleading
// MDBX_EKEYMISMATCH instead of the expected ErrStaleSeal.
func checkQMDBLeaderSealParent(tx kv.Tx, blockNumber uint64, parentHash types.Hash) error {
	if blockNumber == 0 {
		return nil
	}
	appliedNumber, appliedHash, ok, err := rawdb.ReadQMDBApplied(tx)
	if err != nil {
		return fmt.Errorf("reading QMDB applied head for sealed block %d: %w", blockNumber, err)
	}
	if ok && (appliedNumber != blockNumber-1 || appliedHash != parentHash) {
		return fmt.Errorf("sealed block %d parent %x is no longer the applied head (%d/%x): %w",
			blockNumber, parentHash[:8], appliedNumber, appliedHash[:8], ErrStaleSeal)
	}
	return nil
}

// blockWritePhases is one writeBlockWithState's breakdown, the fields of the
// "blockwrite phases" line (benchmarks read it through blockWritePhasesHook).
type blockWritePhases struct {
	Begin, Receipts, Block, Evidence, State time.Duration
	ChgTruncate, ChgSets, ChgHistory, Root2 time.Duration
	QMDBFlush, QMDBMeta, Snapshot, Commit   time.Duration
	Post, Total                             time.Duration
	// Prep is the prepared state write's run off the transaction (P11),
	// PrepWait the write's wait for the preparations before its
	// transaction opened (part of Total, not of any phase).
	Prep, PrepWait time.Duration
	// PrepWaitTxn is the part of PrepWait spent inside the transaction
	// (N42_LAG_WRITE_TXN_EARLY), not before it.
	PrepWaitTxn time.Duration
	// TxnEarly: the write took N42_LAG_WRITE_TXN_EARLY's order.
	TxnEarly bool
	PrepFast bool // applied from prepared rows (not a replay)
	// PrepEarly: the preparation started inside the block's root
	// (N42_LAG_WRITE_EARLY_PREP); PrepLead is how long before the hand-off
	// it started.
	PrepEarly bool
	PrepLead  time.Duration
	// PrepSharded: the preparation took the sharded path (its phases are
	// set).
	PrepSharded bool
	// Frames is the frame store write's run (its own transaction),
	// FramesWait the write's wait for it before committing.
	Frames, FramesWait time.Duration
}

// blockWritePhasesHook, when set (benchmarks), receives every write's
// breakdown on the writing goroutine.
var blockWritePhasesHook func(number uint64, ph blockWritePhases)

// writeBlockWithState persists block, receipts, state, and reward data, then
// decides whether a reorg is needed. Returns the resulting WriteStatus.
// Callers hold bc.lock; a write the ordered writer has in flight is joined
// first (lag_writer.go).
//
// blockGas, when known, is the header gas figure execution returned
// (HeaderGasUsed); under deferred execution it is stored with the block's
// result.
func (bc *BlockChain) writeBlockWithState(blk block.IBlock, receipts []*block.Receipt, ibs *state.IntraBlockState, nopay map[types.Address]*uint256.Int, blockGas *uint64) (status WriteStatus, retErr error) {
	if err := bc.joinLagWrite(); err != nil {
		return NonStatTy, err
	}
	return bc.writeBlockWithStateOpt(blk, receipts, ibs, nopay, blockGas, nil, nil)
}

// pipeWrite is what a range catch-up pipeline's hand-off captured for one
// block's write on the importing goroutine, while the live QMDB tree was
// exactly at the block: the tree's flush rows, the undo record and the
// block's executed result. The writer goroutine replays them instead of
// touching the tree, and leaves CommitFlushed / EvictFlushed / TakeUndo to
// the join on the importing goroutine (catchup_pipeline.go).
type pipeWrite struct {
	flush  qmdbFlushRows
	undo   *qmdb.BlockUndo
	result rawdb.ExecutedResult
	// beforeCommit, when set, runs at the end of the write transaction
	// (tests: a failed write rolls back every row of the block).
	beforeCommit func(number uint64) error
	// tx, when set, is a batch transaction several blocks are written into
	// (2b); the batch commits it. The block is then neither added to the
	// block cache nor its total difficulty to the td cache here: both make
	// a block look stored, so the batch adds them after its commit (td).
	tx kv.RwTx
	td *uint256.Int
}

// qmdbWriteGetterForTest, when set, wraps the getter the live QMDB tree reads
// through during a non-pipelined block write. Tests only.
var qmdbWriteGetterForTest func(qmdb.Getter) qmdb.Getter

// writeBlockWithStateMode is writeBlockWithState; with pw set it is a range
// catch-up pipeline's write (see pipeWrite), whose call joined the ordered
// writer before it started.
func (bc *BlockChain) writeBlockWithStateMode(blk block.IBlock, receipts []*block.Receipt, ibs *state.IntraBlockState, nopay map[types.Address]*uint256.Int, blockGas *uint64, pw *pipeWrite) (status WriteStatus, retErr error) {
	if pw == nil {
		return bc.writeBlockWithState(blk, receipts, ibs, nopay, blockGas)
	}
	return bc.writeBlockWithStateOpt(blk, receipts, ibs, nopay, blockGas, nil, pw)
}

// writeBlockWithStateJob is the ordered writer's write of j (its own
// goroutine): the same transaction, with the QMDB rows and undo record
// captured at the hand-off and no tree bookkeeping after the commit (the
// joiner does it).
func (bc *BlockChain) writeBlockWithStateJob(j *lagWriteJob) (WriteStatus, error) {
	return bc.writeBlockWithStateOpt(j.blk, j.receipts, j.ibs, j.nopay, &j.blockGas, j, nil)
}

// writeBlockWithStateOpt writes one block. job (the ordered writer) and pw
// (the range catch-up pipeline) are exclusive; both carry what the live QMDB
// tree would answer, so with either set the tree is not touched.
func (bc *BlockChain) writeBlockWithStateOpt(blk block.IBlock, receipts []*block.Receipt, ibs *state.IntraBlockState, nopay map[types.Address]*uint256.Int, blockGas *uint64, job *lagWriteJob, pw *pipeWrite) (status WriteStatus, retErr error) {
	// The receipts future of this block: the import's, or the one the hand-off
	// took with it.
	var future *receiptsResultFuture
	writeCtx := bc.ctx
	switch {
	case pw != nil:
		// The pipeline computed the block's result at its hand-off.
	case job == nil:
		future = bc.receiptsFuture
	default:
		future = job.future
		// A handed-off write finishes even when shutdown cancels bc.ctx.
		writeCtx = bc.headWriteContext()
	}
	concreteBlock, err := requireConcreteBlock(blk, "unexpected block type")
	if err != nil {
		return NonStatTy, err
	}
	blockNumber, err := requireBlockNumber(concreteBlock, "block number unavailable")
	if err != nil {
		return NonStatTy, err
	}
	// OpenTelemetry: trace block write operations.
	bcTracer := tracing.Tracer("blockchain")
	_, span := tracing.StartSpan(bc.ctx, bcTracer, "blockchain.writeBlockWithState")
	span.SetAttributes(
		tracing.Int64Attr("block.number", int64(blockNumber.Uint64())),
		tracing.StringAttr("block.hash", blk.Hash().String()),
		tracing.Int64Attr("block.tx_count", int64(len(blk.Body().Transactions()))),
		tracing.Int64Attr("block.receipt_count", int64(len(receipts))),
	)
	inBatch := pw != nil && pw.tx != nil
	defer func() {
		if retErr == nil && bc.blockCache != nil && !inBatch {
			// Commit-to-canonical of this block runs two views later and looks
			// in the block cache first; nothing added the imported (or sealed)
			// instance, so every commit decoded 163k transactions from MDBX
			// inside the write transaction and hashed each again for the tx
			// index (35zzm follower profile: 0.9 s + 3.1 s of 25). This
			// instance has every transaction hash memoised.
			//
			// Unconditional (pre-existing, 6445f1bf): this is the HEAD
			// behaviour and is NOT gated by N42_BLOCK_CACHE_PRIME. Only the
			// CommitToCanonicalWith cache-miss prime below is gated (S64,
			// docs/QS_QUEUE.md) -- commander's ruling 2026-10-01: unset must
			// match today's behaviour exactly.
			bc.blockCache.Add(concreteBlock.Hash(), concreteBlock)
		}
		if retErr != nil {
			tracing.SetSpanError(span, retErr)
		} else {
			tracing.SetSpanOK(span)
		}
		span.End()
	}()

	var externTd *uint256.Int
	isolatedQMDBSeal := false
	if job == nil && pw == nil && ibs != nil && bc.qmdbEnabled && bc.qmdbRootComputer != nil {
		if rc := ibs.GetRootComputer(); rc != nil && rc != state.RootComputer(bc.qmdbRootComputer) {
			isolatedQMDBSeal = true
		}
	}

	// Block-write phase timings — OBSERVABILITY ONLY, no behaviour change.
	// The write path is the dominant term in a leader's ViewStart→ProposalSent
	// window (~1.5s measured live at 14k tx/block) and had no breakdown; these
	// counters split it. Everything here is plain wall-clock arithmetic on the
	// goroutine that already owns bc.lock, so no lock or ordering is added.
	// The aggregate commit cost is derived from Update wall time minus the
	// BeginRw wait and closure time. It includes page reclamation, writes and
	// sync, not just fsync. Optional native traces separate those stages.
	_, directMDBX := bc.ChainDB.(*mdbx.MdbxKV)
	traceNativeCommit := directMDBX && mdbx.CommitTraceEnabled()
	earlyWriteback := directMDBX && mdbx.EarlyWritebackEnabled() && len(concreteBlock.Transactions()) >= 2048
	var writeTxID uint64
	var dEarlyWriteback time.Duration
	var earlyWritebackRequests int
	var (
		tUpdateStart  = time.Now()
		tClosureStart time.Time
		tPhase        time.Time
		dInClosure    time.Duration
		dReceipts     time.Duration
		dBlock        time.Duration
		dEvidence     time.Duration
		dState        time.Duration
		dChangeset    time.Duration
		// chgset is three separate operations and only their sum was ever
		// measured. It is the second-largest write phase (~290 ms of a ~870 ms
		// import at 22,857 tx), so "which of the three" decides what is worth
		// attacking -- and the rig's history is that a per-transaction write
		// nobody needs is where the wins are (N42_TXINDEX_TAIL was 2.5x).
		dChgTruncate time.Duration
		dChgSets     time.Duration
		dChgHistory  time.Duration
		// histStaged: this block's changesets went to ChangeSetStaged
		// (deferred catch-up history).
		histStaged bool
		dRoot2     time.Duration
		dQMDBFlush time.Duration
		dQMDBMeta  time.Duration
		dSnapshot  time.Duration
		dPost      time.Duration
		// The prepared state write (P11): its own run, off the transaction,
		// and the write's wait for it (and the Log rows) before the
		// transaction opened.
		dPrep, dPrepWait time.Duration
		// N42_LAG_WRITE_EARLY_PREP: the preparation started in the root,
		// dPrepLead before the hand-off.
		prepEarly bool
		dPrepLead time.Duration
		// The write transactions that released the MDBX writer while this
		// one waited to begin, and the one holding it when the wait began
		// ("tag:heldMs"; "" when the writer was free).
		beginBehind string
		beginHolder string
		// The BeginTxn wait alone (begin also holds the Go-side overhead).
		dBeginWait time.Duration
		// N42_CANON_FOLD: canonical commits folded into this transaction and
		// the time their rows took.
		nCanonFolded int
		dCanonFold   time.Duration
		// The frame store write (P11): its own run and the commit's wait.
		dFrames, dFramesWait time.Duration
		framesW              *framesWrite
		prepFast             bool
		// Distinct accounts and slots the block changed, captured inside the
		// write closure so the log line outside it can report them.
		nAccts int
		nSlots int
	)

	// The ordered writer's block arrives with its CommitBlock, changeset rows
	// and Log rows prepared off this write (lag_writer.go). They are waited
	// for before the transaction opens, so the MDBX writer lock -- which the
	// history fold and the commit path also take -- is not held across the
	// wait.
	var (
		prepared     *state.PreparedStateWrite
		preparedLogs *rawdb.PreparedLogs
	)
	// N42_LAG_WRITE_TXN_EARLY (lag_write_txn_early.go): the transaction
	// opens without waiting for the preparations; the rows that need neither
	// are written first and each preparation is waited for where its rows go.
	txnEarly := job != nil && lagWriteTxnEarly && job.prep != nil && ibs != nil
	// dPrepWaitTxn: the wait for the state preparation inside the
	// transaction (txnEarly only; part of the closure, not of a phase).
	var dPrepWaitTxn time.Duration
	waitPrep := func() error {
		p, err := job.prep.wait()
		if err != nil {
			return fmt.Errorf("preparing the state write of block %d: %w", blockNumber.Uint64(), err)
		}
		prepared, dPrep = p, job.prep.took
		prepEarly = job.prep.early
		if prepEarly {
			dPrepLead = job.handAt.Sub(job.prep.start)
		}
		return nil
	}
	if job != nil {
		job.mark(lwpPrepWait)
		tWait := time.Now()
		if job.prep != nil && ibs != nil && !txnEarly {
			if err := waitPrep(); err != nil {
				return NonStatTy, err
			}
		}
		if job.logs != nil && len(receipts) > 0 && !txnEarly {
			preparedLogs = job.logs.wait()
		}
		dPrepWait = time.Since(tWait)
		job.mark(lwpBegin)
	}

	// The gate also tells a yielding history fold (N42_HISTORY_FOLD_YIELD,
	// N42_HISTORY_BACKFILL_YIELD_WRITER) that a block write wants the writer.
	lagTx := job != nil && (lagWriteDeferBG || historyFoldYieldOn || historyBackfillYieldWriterOn)
	if lagTx {
		lagBGGate.enter()
	}
	var commitStats mdbx.CommitStats
	writeTag := "blockWrite"
	if job == nil {
		writeTag = "blockWriteSync"
	}
	// The live QMDB tree's cold reader and leaf store still point at the
	// execution read tx, which evmRecord rolled back (or detached) before this
	// write. FlushTo's dead-row reclaim reads leaf blobs and entry rows through
	// them, and through a finished tx every read fails: the reclaim then
	// mistook each twig for blob-less, rebuilt it from nothing, and logged a
	// rehydration root mismatch per dead slot (55.8 s of qflush on an 18k-tx
	// block). Point both at THIS write tx for the whole write, and detach once
	// it ends so nothing faults through it afterwards. A captured write (the
	// ordered writer's, the catch-up pipeline's) runs on the writer goroutine
	// and never touches the tree: its rows were captured at the hand-off,
	// through the hand-off's own read tx.
	liveQMDBWrite := job == nil && pw == nil && ibs != nil && bc.qmdbEnabled && bc.qmdbRootComputer != nil
	if liveQMDBWrite {
		// Panic path: a panic inside the write (or in the post-commit
		// bookkeeping) skips the explicit detaches below and would leave the
		// tree reading through a finished tx. The success path still
		// detaches explicitly, AFTER EvictFlushed, which needs a reader set.
		defer bc.qmdbRootComputer.SetCold(nil)
	}
	update := bc.ChainDB.Update
	if inBatch {
		update = func(_ context.Context, f func(kv.RwTx) error) error { return f(pw.tx) }
	}
	if err := update(kv.WithRwTag(writeCtx, writeTag), func(tx kv.RwTx) error {
		tClosureStart = time.Now()
		job.mark(lwpBody)
		if liveQMDBWrite {
			var g qmdb.Getter = tx
			if qmdbWriteGetterForTest != nil {
				g = qmdbWriteGetterForTest(g)
			}
			bc.qmdbRootComputer.SetCold(g)
		}
		if d, ok := tx.(interface {
			RwBeginBehind() (time.Duration, string)
			RwWaitHolder() string
		}); ok {
			dBeginWait, beginBehind = d.RwBeginBehind()
			beginHolder = d.RwWaitHolder()
		}
		if native, ok := tx.(*mdbx.MdbxTx); ok && job != nil {
			native.RecordCommitStats(&commitStats)
		}
		if traceNativeCommit {
			writeTxID = tx.ViewID()
		}
		startWriteback := func() error {
			if !earlyWriteback {
				return nil
			}
			native, ok := tx.(*mdbx.MdbxTx)
			if !ok {
				return nil
			}
			started := time.Now()
			requested, err := native.StartWriteback()
			dEarlyWriteback += time.Since(started)
			if requested {
				earlyWritebackRequests++
			}
			if err != nil {
				return fmt.Errorf("early data writeback for block %d: %w", blockNumber.Uint64(), err)
			}
			return nil
		}
		// Reject an in-flight leader candidate before touching receipts, logs,
		// changesets, or any other append-only table. The applied head can move
		// while the isolated candidate is being built.
		if isolatedQMDBSeal {
			if err := checkQMDBLeaderSealParent(tx, blockNumber.Uint64(), blk.ParentHash()); err != nil {
				return err
			}
		}
		ptd, err := rawdb.ReadTd(tx, blk.ParentHash(), uint256.NewInt(0).Sub(blockNumber, uint256.NewInt(1)).Uint64())
		if err != nil {
			return fmt.Errorf("reading parent td for block %d: %w", blockNumber.Uint64(), err)
		}
		if ptd == nil {
			return consensus.ErrUnknownAncestor
		}

		externTd = uint256.NewInt(0).Add(ptd, blk.Difficulty())
		if err := rawdb.WriteTd(tx, blk.Hash(), blockNumber.Uint64(), externTd); err != nil {
			return err
		}
		log.Trace("writeTd:", "number", blockNumber.Uint64(), "hash", blk.Hash(), "td", externTd.Uint64())

		writeReceiptRows := func() error {
			if len(receipts) == 0 {
				return nil
			}
			if txnEarly && job.logs != nil {
				preparedLogs = job.logs.wait()
			}
			{
				tPhase = time.Now()
				encoded := future.encodedFor(blk.Hash(), receipts)
				logs := preparedLogs
				if err := rawdb.AppendReceiptsEncoded(tx, blockNumber.Uint64(), receipts, encoded); err != nil {
					log.Errorf("rawdb.AppendReceipts failed err= %v", err)
					return err
				}
				if logs != nil {
					err = rawdb.WriteLogIndexPrepared(tx, blockNumber.Uint64(), logs)
				} else {
					err = rawdb.WriteLogIndex(tx, blockNumber.Uint64(), receipts)
				}
				if err != nil {
					log.Errorf("rawdb.WriteLogIndex failed err= %v", err)
					return err
				}
				dReceipts = time.Since(tPhase)
			}
			return nil
		}
		writeReceipts := func() error {
			if err := writeReceiptRows(); err != nil {
				return err
			}
			// This path keeps the log index for every block it writes (a block
			// without receipts has nothing to index), so the first block written
			// here starts the index coverage: 1 on a genesis-started chain, P+1
			// on a snapshot-installed node. Set once, see MarkLogIndexedFrom.
			if err := rawdb.MarkLogIndexedFrom(tx, blockNumber.Uint64()); err != nil {
				return fmt.Errorf("mark log index coverage at block %d: %w", blockNumber.Uint64(), err)
			}
			return nil
		}
		writeBlockRows := func() error {
			tPhase = time.Now()
			if job != nil && job.frames != nil {
				// The frames are on their way to the frame store; the commit
				// below waits for them.
				if err := rawdb.WriteBlockFramesStored(tx, concreteBlock); err != nil {
					return err
				}
			} else if err := rawdb.WriteBlock(tx, concreteBlock); err != nil {
				return err
			}
			// Frames named by the block are in this batch's Frames rows. Dropping
			// them from the store before the batch commits is safe: the block is
			// already in memory, and a failed commit fails the import, whose
			// retry resolves the frames from the block it still holds.
			bc.framesPersisted(concreteBlock)
			dBlock = time.Since(tPhase)

			// Persist the per-block BLS committee evidence in the same atomic batch —
			// on EVERY node, not just the producing leader. The simulated pool is
			// deterministic (same seed on all nodes), so followers regenerate the
			// byte-identical CE at import. Without this, only each block's leader
			// held its own CE; under leader rotation the NEXT leader had no parent
			// CE to derive ParentBeaconRoot from and the resealed chain's evidence
			// chain broke at the first live block (7-node smoke, blocks 1001+).
			if bc.committeePool != nil {
				tPhase = time.Now()
				if err := bc.writeConsensusEvidence(tx, concreteBlock); err != nil {
					return err
				}
				dEvidence = time.Since(tPhase)
			}
			return nil
		}

		plainWriter := state.NewPlainStateWriter(tx, tx, blockNumber.Uint64())
		var stateWriter state.WriterWithChangeSets = plainWriter
		if cache := layered.ExtractCache(bc.ChainDB); cache != nil {
			stateWriter = state.NewCachedStateWriter(stateWriter, cache)
		}

		// Wrap with DiffCollector to capture state diffs for snapshot acceleration.
		var diffCollector *statesnapshot.DiffCollector
		if bc.snapshotTree != nil {
			diffCollector = statesnapshot.NewDiffCollector(stateWriter)
			stateWriter = diffCollector
		}

		// ibs may be nil when the block was accepted via ZK proof fast path
		// (EVM re-execution skipped). In that case, skip state commit since
		// the proven state root is trusted.
		// The ordered writer's block arrives with its CommitBlock done off
		// this transaction (lag_writer.go stateWritePrep); applying it is the
		// state phase.
		writeStateRows := func() error {
			if prepared != nil && (diffCollector != nil || stateWriter != state.WriterWithChangeSets(plainWriter)) {
				// lagWriteUsable admits no snapshot tree or read-through cache,
				// the writers prepared rows would bypass.
				return fmt.Errorf("prepared state write of block %d under a wrapped state writer", blockNumber.Uint64())
			}
			if ibs != nil {
				tPhase = time.Now()
				if prepared != nil {
					if err := prepared.WriteState(tx, stateWriter); err != nil {
						return err
					}
					prepFast = prepared.Fast()
				} else if err := ibs.CommitBlock(bc.chainConfig.Rules(blockNumber.Uint64()), stateWriter); err != nil {
					return err
				}
				dState = time.Since(tPhase)
				if prepared != nil {
					nAccts, nSlots = prepared.ChangedCounts(plainWriter)
				} else {
					nAccts, nSlots = plainWriter.ChangedCounts()
				}
				if err := startWriteback(); err != nil {
					return err
				}
				tPhase = time.Now()
				job.mark(lwpChgset)
				// A prior attempt at this height (hotstuff view-change re-production,
				// a competing same-height proposal, or a reorg re-import) may have
				// already written AccountChangeSet/StorageChangeSet rows for this
				// blockNum. Those tables are AppendDup (strictly-increasing key,data);
				// re-writing the same height collides → MDBX_EKEYMISMATCH and the node
				// wedges. Clear any rows ≥ this height first — a no-op on the
				// strictly-forward happy path, and safe (same tx as the re-append).
				tSub := time.Now()
				if err := changeset.Truncate(tx, blockNumber.Uint64()); err != nil {
					return fmt.Errorf("truncating stale changesets for block %d failed: %w", blockNumber.Uint64(), err)
				}
				if err := changeset.TruncateStaged(tx, blockNumber.Uint64()); err != nil {
					return fmt.Errorf("truncating stale staged changesets for block %d failed: %w", blockNumber.Uint64(), err)
				}
				dChgTruncate = time.Since(tSub)
				tSub = time.Now()
				// Range catch-up with deferred history: one staged row instead of
				// the DupSort changeset rows and the index update. Node-local; the
				// background backfill restores both (see changeset.staged.go). A
				// prepared write (the ordered writer) has its rows encoded
				// already and is never staged.
				csw := plainWriter.ChangeSetWriter()
				histStaged = prepared == nil && csw != nil && bc.catchUpHistoryDeferred()
				if histStaged {
					if err := csw.WriteStagedChangeSets(); err != nil {
						return fmt.Errorf("staging changesets for block %d failed: %w", blockNumber.Uint64(), err)
					}
				} else if prepared != nil {
					err = prepared.WriteChangeSets(tx, stateWriter)
				} else {
					err = stateWriter.WriteChangeSets()
				}
				if err != nil {
					return fmt.Errorf("writing changesets for block %d failed: %w", blockNumber.Uint64(), err)
				}
				dChgSets = time.Since(tSub)
				tSub = time.Now()
				// The index is built in block order: once a block's index update
				// is deferred, every later one is too until the backfill clears
				// the lag marker (only when the index is maintained inline here).
				lagging := false
				if !state.HistoryIndexDisabled() && !state.HistoryIndexDeferred() {
					lagging = histStaged
					if !lagging {
						_, lagging, err = changeset.ReadHistoryLag(tx)
						if err != nil {
							return fmt.Errorf("reading history lag for block %d failed: %w", blockNumber.Uint64(), err)
						}
					}
				}
				if lagging {
					if err := changeset.ExtendHistoryLag(tx, blockNumber.Uint64()); err != nil {
						return fmt.Errorf("recording deferred history for block %d failed: %w", blockNumber.Uint64(), err)
					}
				} else if prepared != nil {
					err = prepared.WriteHistory(stateWriter)
				} else {
					err = stateWriter.WriteHistory()
				}
				if err != nil {
					return fmt.Errorf("writing history for block %d failed: %w", blockNumber.Uint64(), err)
				}
				dChgHistory = time.Since(tSub)
				dChangeset = time.Since(tPhase)
				if err := startWriteback(); err != nil {
					return err
				}
			}

			// Flush JMT dirty nodes into the current MDBX transaction and persist root.
			// Skip when ibs is nil (ZK fast path): no EVM was executed, so no JMT
			// updates occurred. Writing the JMT root here would incorrectly persist
			// the parent's root as the current block's root.
			if ibs != nil && bc.jmtEnabled && bc.jmtCommitment != nil {
				mdbxNodeStore := jmtstore.NewMDBXStore(tx, jmtstore.JMTNodeTable)
				if err := bc.jmtCommitment.Tree().FlushTo(mdbxNodeStore); err != nil {
					return fmt.Errorf("flushing JMT nodes for block %d failed: %w", blockNumber.Uint64(), err)
				}
				jmtRoot := jmt.Hash(bc.jmtCommitment.Root())
				if err := jmtstore.WriteJMTRoot(tx, jmtRoot); err != nil {
					return fmt.Errorf("writing JMT root for block %d failed: %w", blockNumber.Uint64(), err)
				}
				if err := jmtstore.WriteJMTVersion(tx, blockNumber.Uint64()); err != nil {
					return fmt.Errorf("writing JMT version for block %d failed: %w", blockNumber.Uint64(), err)
				}
				// Update in-memory version after all DB writes succeed within this tx.
				bc.jmtCommitment.Tree().SetVersion(blockNumber.Uint64())
			}

			// Flush BMT dirty nodes into the current MDBX transaction.
			if ibs != nil && bc.bmtEnabled && bc.bmtCommitment != nil {
				bmtNodeStore := bmtstore.NewMDBXStore(tx, bmtstore.BMTNodeTable)
				if err := bc.bmtCommitment.Tree().FlushTo(bmtNodeStore); err != nil {
					return fmt.Errorf("flushing BMT nodes for block %d failed: %w", blockNumber.Uint64(), err)
				}
				bmtRoot := bc.bmtCommitment.Root()
				if err := bmtstore.WriteBMTRoot(tx, bmtRoot); err != nil {
					return fmt.Errorf("writing BMT root for block %d failed: %w", blockNumber.Uint64(), err)
				}
			}

			// Flush Verkle dirty nodes into the current MDBX transaction.
			if ibs != nil && bc.verkleEnabled && bc.verkleCommitment != nil {
				verkleNodeStore := verklestore.NewMDBXStore(tx, verklestore.VerkleNodeTable)
				if _, _, err := bc.verkleCommitment.FlushTo(verkleNodeStore); err != nil {
					return fmt.Errorf("flushing Verkle nodes for block %d failed: %w", blockNumber.Uint64(), err)
				}
				if err := verklestore.WriteVerkleVersion(tx, blockNumber.Uint64()); err != nil {
					return fmt.Errorf("writing Verkle version for block %d failed: %w", blockNumber.Uint64(), err)
				}
			}

			// Flush MPT branches + trie state checkpoint for crash recovery.
			if ibs != nil && bc.mptEnabled && bc.mptRootComputer != nil {
				if err := bc.mptRootComputer.SaveCheckpoint(tx, blockNumber.Uint64(), blk.StateRoot()); err != nil {
					return fmt.Errorf("MPT checkpoint for block %d failed: %w", blockNumber.Uint64(), err)
				}
			}
			return nil
		}

		// Flush QMDB positional entry log + twig meta into the current MDBX tx,
		// evict the just-flushed window from RAM, and record the per-block undo
		// for the recent-blocks eth_getProof window. The world root is carried by
		// header.Root (ComputeRoot returned it), so no separate root row is needed.
		writeQMDBRows := func() error {
			if ibs != nil && bc.qmdbEnabled && bc.qmdbRootComputer != nil {
				// Leader path: the miner computes the sealed root on an ISOLATED
				// computer (speculative builds must not touch the live tree), so
				// at this point the live tree has NOT applied the block — flushing
				// would be a no-op, the undo row would be synthesized empty, and
				// the applied marker would advance over state the tree never saw
				// (the zero-receipts fingerprint; every block this node led then
				// desynced its committed state from the importing majority).
				// Replay the SNAPSHOTTED dirty set (the exact ops the sealed root
				// was computed from) on the live computer: it must reproduce the
				// sealed header root byte-for-byte — a mismatch aborts the write
				// before anything is persisted. Re-collecting from the ibs is NOT
				// equivalent: collection faults objects and merges journal
				// dirties, and on an append-only commitment one extra no-op entry
				// shifts the root (observed live: isolated and live instances of
				// the same store agreed on synthetic ops but the second
				// IntermediateRoot collection diverged).
				if rc := ibs.GetRootComputer(); rc != nil && rc != state.RootComputer(bc.qmdbRootComputer) {
					// Stale-seal gate: the sealed block extends its PARENT, but the
					// applied head may have moved past it while the seal was in
					// flight (a competing same-height candidate imported first —
					// observed live as a burst of reproduce-guard trips: the
					// replay ran on a tree already holding the sibling, failed
					// deterministically, and burned the leader's view with a
					// scary error for a block that had simply lost the race).
					// A seal whose parent is no longer the applied head has lost;
					// drop it quietly instead of replaying onto the wrong base.
					if err := checkQMDBLeaderSealParent(tx, blockNumber.Uint64(), blk.ParentHash()); err != nil {
						return err
					}
					accts, stor := ibs.LastRootDirtySet()
					if accts == nil && stor == nil {
						return fmt.Errorf("leader block %d has no snapshotted dirty set to replay onto the live QMDB tree", blockNumber.Uint64())
					}
					sealedRoot := blk.StateRoot()
					if hdr, ok := blk.Header().(*block.Header); ok && bc.chainConfig != nil && bc.chainConfig.IsDeferredExecution(hdr.Time) {
						// The header carries the parent's root; the build's own
						// root is what the live tree must reproduce.
						own, ok := ibs.LastIntermediateRoot()
						if !ok {
							return fmt.Errorf("deferred execution: sealed block %d has no computed root", blockNumber.Uint64())
						}
						sealedRoot = own
					}
					tPhase = time.Now()
					bc.qmdbRootComputer.SetCold(tx)
					// S58 (docs/QS_BLOCK_TIME_BUDGET.md 6f9): N42_QMDB_SINGLE_FOLD
					// routes this replay through ComputeRootShared's own explicit
					// matched/mismatched counters instead of the inline comparison
					// below; v1 still applies AND folds on the live tree (see its
					// own doc comment) -- byte-for-byte the same cost as today,
					// proving equivalence before a later round trusts sealedRoot
					// alone and skips the live fold for the real ~59ms/block.
					var liveRoot types.Hash
					var cerr error
					if QMDBSingleFoldEnabled() {
						var matched bool
						liveRoot, matched, cerr = bc.qmdbRootComputer.ComputeRootShared(accts, stor, sealedRoot)
						if cerr == nil && !matched {
							return fmt.Errorf("live QMDB tree root %x does not reproduce sealed root %x at block %d",
								liveRoot[:8], sealedRoot.Bytes()[:8], blockNumber.Uint64())
						}
					} else {
						liveRoot, cerr = bc.qmdbRootComputer.ComputeRoot(accts, stor)
						if cerr == nil && liveRoot != sealedRoot {
							return fmt.Errorf("live QMDB tree root %x does not reproduce sealed root %x at block %d",
								liveRoot[:8], sealedRoot.Bytes()[:8], blockNumber.Uint64())
						}
					}
					if cerr != nil {
						return fmt.Errorf("replaying sealed block %d onto the live QMDB tree: %w", blockNumber.Uint64(), cerr)
					}
					dRoot2 = time.Since(tPhase)
				}
				tPhase = time.Now()
				job.mark(lwpQFlush)
				if job != nil {
					// The rows the hand-off captured from the tree at this block
					// (N42_LAG_HANDOFF_LEAN: once its capture is done).
					if job.prep != nil && !chanClosed(job.prep.done) {
						job.qPrepBusy = true
					}
					if job.capture != nil {
						tCap := time.Now()
						if _, err := job.capture.Wait(); err != nil {
							return fmt.Errorf("capturing QMDB rows of block %d: %w", blockNumber.Uint64(), err)
						}
						job.qCapWait = time.Since(tCap)
					}
					if err := job.flush.replay(tx); err != nil {
						return fmt.Errorf("writing QMDB entries for block %d failed: %w", blockNumber.Uint64(), err)
					}
				} else if pw != nil {
					// The rows FlushTo produced at the hand-off, when the tree was
					// exactly at this block.
					if err := pw.flush.replay(tx); err != nil {
						return fmt.Errorf("writing captured QMDB entries for block %d failed: %w", blockNumber.Uint64(), err)
					}
				} else if _, err := bc.qmdbRootComputer.FlushTo(tx); err != nil {
					return fmt.Errorf("flushing QMDB entries for block %d failed: %w", blockNumber.Uint64(), err)
				}
				dQMDBFlush = time.Since(tPhase)
				if err := startWriteback(); err != nil {
					return err
				}
				tPhase = time.Now()
				// EvictFlushed / TakeUndo / CommitFlushed run AFTER this tx commits
				// (below, outside the Update): running them here consumed the undo
				// and dropped the flushed window from RAM while the tx could still
				// roll back — a late failure then had no undo to peel with, a flush
				// cursor pointing past rows that never reached disk, and evicted
				// entries recoverable from nowhere. Peek at the undo without
				// consuming it; the failure path needs it intact.
				var undo *qmdb.BlockUndo
				if job != nil {
					undo = job.undo
				} else if pw != nil {
					undo = pw.undo
				} else if undo = bc.qmdbRootComputer.LastUndo(); undo == nil {
					undo = &qmdb.BlockUndo{PrevNextSlot: bc.qmdbRootComputer.Tree().NextSlot()}
				}
				if err := rawdb.WriteQMDBUndo(tx, blockNumber.Uint64(), undo); err != nil {
					return fmt.Errorf("writing QMDB undo for block %d failed: %w", blockNumber.Uint64(), err)
				}
				// Opt-in full-history journal, from the same undo record and in
				// the same tx (no-op unless --state.qmdb-history). A lag write
				// journals from the tree's cursor and top band captured at its
				// hand-off: the live tree may hold its child's root by now.
				if job != nil {
					if fn := lagWriteBeforeJournalForTest; fn != nil {
						fn(job)
					}
					if err := bc.journalQMDBBlockAt(tx, blockNumber.Uint64(), undo, job.hist); err != nil {
						return err
					}
				} else if err := bc.journalQMDBBlock(tx, blockNumber.Uint64(), undo); err != nil {
					return err
				}
				// Track the applied-chain head (which block's state the world state
				// reflects) — the branch-switch unwind reverts to this marker's
				// lineage until it matches an incoming block's parent.
				// FINGERPRINT: a tx-bearing block advancing the marker with zero
				// receipts is exactly the live-fire divergence signature (marker
				// ahead of the executed state → permanent nonce-too-high replay
				// wedge). Root cause under investigation — this line identifies
				// the guilty code path the moment it happens again.
				if len(blk.Transactions()) > 0 && len(receipts) == 0 {
					log.Warn("applied marker advancing over a tx-bearing block with ZERO receipts",
						"number", blockNumber.Uint64(), "hash", blk.Hash().Hex()[:14],
						"txs", len(blk.Transactions()))
				}
				if err := rawdb.WriteQMDBApplied(tx, blockNumber.Uint64(), blk.Hash()); err != nil {
					return fmt.Errorf("writing QMDB applied marker for block %d failed: %w", blockNumber.Uint64(), err)
				}
				if hdr, ok := blk.Header().(*block.Header); ok && bc.chainConfig != nil && bc.chainConfig.IsDeferredExecution(hdr.Time) {
					var result rawdb.ExecutedResult
					switch {
					case pw != nil:
						result = pw.result
					case job != nil:
						// The state preparation may still own ibs
						// (N42_LAG_WRITE_TXN_EARLY): what the hand-off read
						// from it.
						var err error
						if result, err = bc.executedResultFrom(blk, hdr, job.exec, receipts, blockGas, future); err != nil {
							return err
						}
					default:
						var err error
						if result, err = bc.executedResultFrom(blk, hdr, executedStateOf(ibs), receipts, blockGas, future); err != nil {
							return err
						}
					}
					if err := rawdb.WriteExecutedResult(tx, blk.Hash(), result); err != nil {
						return fmt.Errorf("storing execution result of block %d: %w", blockNumber.Uint64(), err)
					}
				}
				if isolatedQMDBSeal {
					// Own build, unverified by anyone yet: keep it out of the
					// sibling convergence until the fleet commits it.
					if err := rawdb.WriteOwnUnverifiedMark(tx, blk.Hash(), blockNumber.Uint64()); err != nil {
						return fmt.Errorf("marking own block %d unverified: %w", blockNumber.Uint64(), err)
					}
				}
				if bn, qmdbUndoWindow := blockNumber.Uint64(), QMDBUndoWindow(); bn > qmdbUndoWindow {
					if err := rawdb.PruneQMDBUndoBelow(tx, bn-qmdbUndoWindow); err != nil {
						return fmt.Errorf("pruning QMDB undo window for block %d failed: %w", bn, err)
					}
				}
				dQMDBMeta = time.Since(tPhase)
			}
			return nil
		}

		if txnEarly && lagWriteQFlushReady {
			// N42_LAG_WRITE_QFLUSH_READY (lag_write_qflush_ready.go): the
			// block rows and the receipts, then the QMDB rows and the state
			// in the order their inputs are ready. Same rows, disjoint
			// tables, one transaction.
			if err := writeBlockRows(); err != nil {
				return err
			}
			if err := writeReceipts(); err != nil {
				return err
			}
			if fn := lagWriteTxnEarlyMidForTest; fn != nil {
				if err := fn(blockNumber.Uint64()); err != nil {
					return err
				}
			}
			waitState := func() error {
				job.mark(lwpPrepWaitTxn)
				tSub := time.Now()
				if err := waitPrep(); err != nil {
					return err
				}
				dPrepWaitTxn += time.Since(tSub)
				job.mark(lwpBody)
				return writeStateRows()
			}
			if lagQFlushFirst(job) {
				job.qFirst = true
				if err := writeQMDBRows(); err != nil {
					return err
				}
				if err := waitState(); err != nil {
					return err
				}
			} else {
				if err := waitState(); err != nil {
					return err
				}
				if err := writeQMDBRows(); err != nil {
					return err
				}
			}
		} else if txnEarly {
			// The rows that need no preparation, then the receipts (their
			// Log rows), then the state once its preparation is done. The
			// tables each group writes are disjoint from the other's, so the
			// transaction's rows are the default order's.
			if err := writeBlockRows(); err != nil {
				return err
			}
			if err := writeQMDBRows(); err != nil {
				return err
			}
			if err := writeReceipts(); err != nil {
				return err
			}
			if fn := lagWriteTxnEarlyMidForTest; fn != nil {
				if err := fn(blockNumber.Uint64()); err != nil {
					return err
				}
			}
			job.mark(lwpPrepWaitTxn)
			tSub := time.Now()
			if err := waitPrep(); err != nil {
				return err
			}
			dPrepWaitTxn = time.Since(tSub)
			job.mark(lwpBody)
			if err := writeStateRows(); err != nil {
				return err
			}
		} else {
			if err := writeReceipts(); err != nil {
				return err
			}
			if err := writeBlockRows(); err != nil {
				return err
			}
			if err := writeStateRows(); err != nil {
				return err
			}
			if err := writeQMDBRows(); err != nil {
				return err
			}
		}

		// Persist LtHash digest alongside JMT root.
		if ibs != nil && bc.ltHashEnabled && bc.ltHashCommitment != nil {
			if err := lthash.WriteLtHashDigest(tx, modules.LtHashDigest, bc.ltHashCommitment.Digest()); err != nil {
				return fmt.Errorf("writing LtHash digest for block %d failed: %w", blockNumber.Uint64(), err)
			}
		}

		// Update snapshot tree with collected diffs.
		if diffCollector != nil && bc.snapshotTree != nil {
			tPhase = time.Now()
			if err := bc.snapshotTree.Update(
				blockNumber.Uint64(),
				blk.Hash(),
				blk.ParentHash(),
				diffCollector.Accounts(),
				diffCollector.AccountDeletions(),
				diffCollector.Storage(),
			); err != nil {
				// Non-fatal: snapshot acceleration is best-effort.
				log.Warn("Failed to update snapshot tree", "block", blockNumber.Uint64(), "err", err)
			}
			dSnapshot = time.Since(tPhase)
		}

		if nopay != nil {
			for addr, v := range nopay {
				if err := rawdb.PutAccountReward(tx, addr, v); err != nil {
					return fmt.Errorf("writing account reward for %s: %w", addr, err)
				}
			}
		}
		if job != nil && job.frames != nil {
			// Imported = durable: the block's frames commit before it does.
			tPhase = time.Now()
			job.mark(lwpFramesWait)
			if err := job.frames.wait(); err != nil {
				return fmt.Errorf("writing the frames of block %d to the frame store: %w", blockNumber.Uint64(), err)
			}
			dFramesWait, dFrames = time.Since(tPhase), job.frames.took
			framesW = job.frames
		}
		if job != nil && job.canonOpened {
			// N42_CANON_FOLD: the canonical commits handed to this write,
			// and the remembered ones it makes applied (canon_fold.go).
			tPhase = time.Now()
			n, err := bc.canonFoldDrain(tx, job)
			if err != nil {
				return fmt.Errorf("folding canonical commits into block %d: %w", blockNumber.Uint64(), err)
			}
			nCanonFolded, dCanonFold = n, time.Since(tPhase)
			if fn := canonFoldAfterDrainForTest; fn != nil {
				if err := fn(blockNumber.Uint64(), n); err != nil {
					return err
				}
			}
		}
		if pw != nil && pw.beforeCommit != nil {
			if err := pw.beforeCommit(blockNumber.Uint64()); err != nil {
				return err
			}
		}
		dInClosure = time.Since(tClosureStart)
		job.mark(lwpCommit)
		return nil
	}); err != nil {
		if lagTx {
			lagBGGate.exit()
		}
		if job == nil && pw == nil && bc.qmdbEnabled && bc.qmdbRootComputer != nil {
			// A captured write leaves the tree to its join (the importing
			// goroutine), which reloads it from the store.
			//
			// The tx rolled back: discard the staged flush cursor and re-queue
			// the staged dead-row reclaims. lastUndo is intentionally KEPT —
			// the peel (revertUncommittedQMDBAppends / the next import's
			// dangling-candidate peel) needs it to strip this block's appends
			// off the in-memory tree.
			bc.qmdbRootComputer.AbortFlushed()
		}
		if liveQMDBWrite {
			bc.qmdbRootComputer.SetCold(nil) // the write tx is gone
		}
		// CommitBlock ran through a CachedStateWriter that eagerly populated
		// the shared read-through cache with this block's post-state. The tx
		// rolled back but the cache did not: the next execution/build would
		// read the failed block's phantom nonces/balances through it. Drop
		// the whole cache — a cold refill is cheap next to phantom state.
		if cache := layered.ExtractCache(bc.ChainDB); cache != nil {
			cache.Clear()
		}
		return NonStatTy, err
	}
	// Captured the instant Update returns, so `dUpdate - begin - inClosure`
	// isolates the aggregate commit path from everything the closure did.
	dUpdate := time.Since(tUpdateStart)
	job.mark(lwpPost)
	if commitDupFast && bc.blockCache != nil && !inBatch {
		// A commit of this block may already be waiting for the writer just
		// released: cache the instance now, not after the post-write work
		// below (the deferred Add stays as the unconditional path).
		bc.blockCache.Add(concreteBlock.Hash(), concreteBlock)
	}
	if lagTx {
		lagBGGate.exit()
	}
	if job == nil && pw == nil && ibs != nil && bc.qmdbEnabled && bc.qmdbRootComputer != nil {
		// (A captured write's join does this on the importing goroutine.)
		// The tx is durable: adopt the staged flush cursor, then evict the
		// flushed window (its rows are now recoverable from cold) and consume
		// the undo so a LATER failure can't peel this committed block's appends
		// with a stale record.
		tPhase = time.Now()
		bc.qmdbRootComputer.CommitFlushed()
		bc.qmdbRootComputer.EvictFlushed() // needs a cold reader set; reads nothing through it
		bc.qmdbRootComputer.TakeUndo()
		bc.qmdbRootComputer.SetCold(nil) // the write tx committed; the next block re-points
		dPost = time.Since(tPhase)
	}

	// One compact, greppable line per written block. `commit` is the derived
	// aggregate commit cost — see the timing block above. Demoted to Debug
	// for sub-5ms writes so a bulk catch-up import (thousands of blocks/s)
	// cannot flood the log; every block on a live 3s chain clears that floor.
	//
	// role=leader is the isolated-seal replay path (this node sealed the block,
	// so root2 re-runs the dirty set on the live tree); role=import is every
	// other write — a follower importing a proposal, and any non-QMDB chain,
	// where root2 is 0 because the root was computed on the live tree already.
	{
		role := "import"
		if isolatedQMDBSeal {
			role = "leader"
		}
		dTotal := time.Since(tUpdateStart)
		dBegin := tClosureStart.Sub(tUpdateStart) - dPrepWait
		dCommit := dUpdate - dPrepWait - dBegin - dInClosure
		fields := []interface{}{
			"n", blockNumber.Uint64(), "role", role, "txs", len(blk.Transactions()),
			"begin", dBegin, "receipts", dReceipts, "block", dBlock, "ce", dEvidence,
			"state", dState, "chgset", dChangeset,
			// chgset's three parts, so the phase can be attacked by name.
			"chgTrunc", dChgTruncate, "chgSets", dChgSets, "chgHist", dChgHistory,
			"root2", dRoot2,
			"qflush", dQMDBFlush, "qmeta", dQMDBMeta, "snap", dSnapshot,
			"commit", dCommit, "post", dPost, "total", dTotal,
			"tMs", time.Now().UnixMilli(),
		}
		if txnEarly {
			fields = append(fields, "txnEarly", 1, "prepWaitTxn", dPrepWaitTxn)
		}
		if commitStats.OK {
			// The commit's own split (libmdbx): preparation, GC update,
			// audit, page write, sync, ending, and the dirty volume written.
			cl := &commitStats.Latency
			fields = append(fields, "cPrep", cl.Preparation, "cGc", cl.GCWallClock, "cAudit", cl.Audit,
				"cWrite", cl.Write, "cSync", cl.Sync, "cEnd", cl.Ending, "cWhole", cl.Whole,
				"dirtyKB", commitStats.DirtyBytes>>10)
		}
		if job != nil {
			// The QMDB rows the hand-off captured, by kind.
			ent, del, twig, leaf, other := job.flush.counts()
			fields = append(fields, "qEnt", ent, "qDel", del, "qTwig", twig, "qLeaf", leaf, "qOther", other)
		}
		if dPrep > 0 {
			fields = append(fields, "prep", dPrep, "prepWait", dPrepWait+dPrepWaitTxn)
			if prepEarly {
				fields = append(fields, "prepEarly", 1, "prepLead", dPrepLead)
				if lagWriteEarlyPrepDelay {
					// Cumulative: early preparations started by the
					// child's launch (the rest at the hand-off).
					fields = append(fields, "prepDelay", 1, "prepByChild", lagEarlyPrepDelayed.Load())
				}
			}
			if ph := prepared.Phases(); ph.Commit > 0 {
				fields = append(fields, "prepLoad", ph.Load, "prepMark", ph.Mark,
					"prepCommit", ph.Commit, "prepReset", ph.Reset, "prepEncode", ph.Encode,
					"prepMerge", ph.Merge, "prepTail", ph.Tail, "prepPending", ph.Pending, "prepLoaded", ph.Loaded, "prepTaken", ph.Taken)
			}
		}
		if future.matches(blk.Hash(), receipts) {
			resUs, rowUs := future.timings()
			fields = append(fields, "resFutUs", resUs, "rowFutUs", rowUs)
		}
		if dFrames > 0 {
			fields = append(fields, "frames", dFrames, "framesWait", dFramesWait)
			if framesW != nil {
				fields = append(fields, "framesStartTMs", framesW.startTMs, "framesEndTMs", framesW.endTMs, "framesEarly", framesW.early)
				// The frame log write's split: the wait for the log's mutex,
				// the append with its data sync, the index update, and the
				// segment roll this write did; frameLogRollUs is the last
				// roll's time under the mutex.
				ft := &framesW.times
				rollUs, _, _ := rawdb.FrameLogRollStats()
				fields = append(fields, "framesLockUs", ft.LockWait.Microseconds(), "framesIoUs", ft.IO.Microseconds(),
					"framesIdxUs", ft.Index.Microseconds(), "framesRollUs", ft.Roll.Microseconds(), "frameLogRollUs", rollUs)
				// r94a finer split: record build (CRC + copy), append vs
				// data sync, the index's begin (frame store write lock),
				// puts and commit, the whole call and the goroutine's own
				// duration (framesTookUs - framesWholeUs = before the call).
				fields = append(fields, "framesEncUs", ft.Encode.Microseconds(), "framesWriteUs", ft.Write.Microseconds(),
					"framesSyncUs", ft.Sync.Microseconds(), "framesIdxBeginUs", ft.IdxBegin.Microseconds(),
					"framesIdxPutUs", ft.IdxPut.Microseconds(), "framesIdxCommitUs", ft.IdxCommit.Microseconds(),
					"framesWholeUs", ft.Whole.Microseconds(), "framesTookUs", framesW.took.Microseconds(), "framesKB", ft.Bytes>>10)
				if ft.IdxPruned > 0 {
					// N42_FRAME_INDEX_FLAT: dropped-segment rows deleted.
					fields = append(fields, "framesIdxPruneUs", ft.IdxPrune.Microseconds(), "framesIdxPruned", ft.IdxPruned)
				}
			}
		}
		if job != nil {
			// The QMDB flush's wait for the hand-off's capture, whether the
			// state preparation still ran beside it, and (QFLUSH_READY)
			// whether it ran before the state rows.
			fields = append(fields, "qCapWaitUs", job.qCapWait.Microseconds(), "qPrepBusy", job.qPrepBusy)
			if job.capture != nil {
				fields = append(fields, "qCapTookUs", job.capture.Took().Microseconds())
				// r96 stage 0: the capture's split. Eviction of the previous
				// window (whole, fold, twig walk; twigs visited / evicted),
				// history settle, root, entry rows, dead rows, the flush's
				// twig walk, twig meta rows, leaf blobs; the forest size, the
				// twigs the walk visited and the twig rows written; the walk
				// kind (0 full scan, 1 changed-twig set, 2 check).
				cs := job.capture.Stats()
				fs := &cs.Flush
				fields = append(fields,
					"qcEvUs", cs.Evict.Microseconds(), "qcEvFoldUs", cs.EvictTwig.Fold.Microseconds(),
					"qcEvWalkUs", cs.EvictTwig.Walk.Microseconds(), "qcEvVisit", cs.EvictTwig.Visited,
					"qcEvicted", cs.EvictTwig.Evicted, "qcHistUs", cs.Hist.Microseconds(),
					"qcRootUs", fs.Root.Microseconds(), "qcEntUs", fs.Entries.Microseconds(),
					"qcDeadUs", fs.Dead.Microseconds(), "qcWalkUs", fs.TwigWalk.Microseconds(),
					"qcTwigUs", fs.TwigRows.Microseconds(), "qcLeafUs", fs.Leaf.Microseconds(),
					"qcMetaUs", fs.Meta.Microseconds(), "qcPackUs", cs.Finish.Microseconds(), "qcTwigs", fs.TwigsForest,
					"qcVisit", fs.TwigsVisited, "qcTwigRows", fs.TwigRowsN, "qcLeafRows", fs.LeafRowsN,
					"qcWalkMode", fs.SetMode)
			}
			// The writer's queue at the hand-off: whether the previous write
			// was still running when the hand-off began, and how many blocks
			// were waiting in the lag import queue.
			fields = append(fields, "qHandBusy", job.handBusy, "qHandQueued", job.handQueued)
			if txnEarly && lagWriteQFlushReady {
				fields = append(fields, "qFirst", job.qFirst)
			}
			if job.canonOpened {
				fields = append(fields, "canonFolded", nCanonFolded, "canonFoldUs", dCanonFold.Microseconds())
			}
		}
		if dBeginWait >= time.Millisecond && (beginBehind != "" || beginHolder != "") {
			fields = append(fields, "beginBehind", beginBehind, "beginWait", dBeginWait, "beginHolder", beginHolder)
		}
		if traceNativeCommit {
			// Join native stage timings to this exact block and write transaction.
			fields = append(fields, "mdbxTxID", writeTxID, "hash", blk.Hash().Hex())
		}
		if earlyWriteback {
			fields = append(fields, "earlyWriteback", dEarlyWriteback, "earlyWritebackRequests", earlyWritebackRequests)
		}
		// Distinct accounts and slots the block changed. The commit cost is set
		// by this COUNT, not by the byte volume: every account update is keyed
		// by address, so each one can land on its own B-tree leaf and each of
		// those pages is written out. 85 MB of device writes per block divided
		// by this is the amplification per changed account.
		if nAccts > 0 || nSlots > 0 {
			fields = append(fields, "accts", nAccts, "slots", nSlots)
		}
		if histStaged {
			fields = append(fields, "histDeferred", true)
		}
		if fn := blockWritePhasesHook; fn != nil {
			fn(blockNumber.Uint64(), blockWritePhases{
				Begin: dBegin, Receipts: dReceipts, Block: dBlock, Evidence: dEvidence,
				State: dState, ChgTruncate: dChgTruncate, ChgSets: dChgSets, ChgHistory: dChgHistory,
				Root2: dRoot2, QMDBFlush: dQMDBFlush, QMDBMeta: dQMDBMeta, Snapshot: dSnapshot,
				Commit: dCommit, Post: dPost, Total: dTotal, Prep: dPrep, PrepWait: dPrepWait + dPrepWaitTxn, PrepFast: prepFast,
				PrepWaitTxn: dPrepWaitTxn, TxnEarly: txnEarly,
				PrepEarly: prepEarly, PrepLead: dPrepLead, Frames: dFrames, FramesWait: dFramesWait,
				PrepSharded: prepared != nil && prepared.Phases().Commit > 0,
			})
		}
		if dTotal >= slowBlockThreshold {
			log.Info("blockwrite phases", fields...)
		} else {
			log.Debug("blockwrite phases", fields...)
		}
	}

	// Refresh the JMT backing store's RO transaction so it sees the just-committed nodes.
	if bc.jmtStoreRefresh != nil {
		bc.jmtStoreRefresh()
	}

	if inBatch {
		pw.td = externTd
	} else if externTd != nil {
		bc.tdCache.Add(blk.Hash(), externTd)
	}

	// For leader-driven consensus (HotStuff) the canonical table, the head
	// pointers and the in-memory head advance ONLY via CommitToCanonical — the
	// QC commit is the single canonicalization authority. The height-first
	// fork-choice below must not run AT ALL for these chains: bc.reorg rewrites
	// canonical ancestor rows and HeadBlockHash via writeHeadBlock and truncates
	// the rows above the fork, so running it for every speculative import on a
	// sibling branch races the commit path — the canonical table goes through
	// non-linked intermediate shapes that the by-number range server feeds to
	// catching-up peers (wedging them; observed live at 13014242), and a
	// HeadBlockHash left on an uncommitted branch poisons both the committed-
	// height floor in unwindForReimport and the startup canonical repair.
	if bc.canonicalByCommitOnly() {
		if _, ok := bc.futureBlocks.Get(blk.Hash()); ok {
			bc.futureBlocks.Remove(blk.Hash())
		}
		return SideStatTy, nil
	}

	reorg, err := bc.forker.ReorgNeeded(bc.CurrentBlock().Header(), blk.Header())
	if err != nil {
		return NonStatTy, err
	}

	if reorg {
		if blk.ParentHash() != bc.CurrentBlock().Hash() {
			if err := bc.reorg(nil, bc.CurrentBlock(), blk); err != nil {
				return NonStatTy, err
			}
		}
		status = CanonStatTy
	} else {
		status = SideStatTy
	}

	if status == CanonStatTy {
		if err := bc.writeHeadBlock(nil, blk); err != nil {
			log.Errorf("failed to save latest blocks, err: %v", err)
			return NonStatTy, err
		}

		// Notify ExEx extensions about the committed block.
		if bc.exexManager != nil {
			bc.exexManager.Notify(&exex.ExExNotification{
				Type:     exex.NotificationCommit,
				Block:    blk,
				Receipts: receipts,
				Hash:     blk.Hash(),
				Number:   blockNumber.Uint64(),
			})
		}
		bc.framesCommitted(concreteBlock)
		bc.notifyBlockCommitted(blockNumber.Uint64())
	}

	if _, ok := bc.futureBlocks.Get(blk.Hash()); ok {
		bc.futureBlocks.Remove(blk.Hash())
	}
	return status, nil
}

// writeConsensusEvidence writes blk's BLS committee evidence (nothing
// without a committee pool).
func (bc *BlockChain) writeConsensusEvidence(tx kv.RwTx, blk *block.Block) error {
	if bc.committeePool == nil {
		return nil
	}
	hdr, ok := blk.Header().(*block.Header)
	if !ok || hdr == nil {
		return nil
	}
	number := hdr.Number.Uint64()
	ce, err := bc.committeePool.BuildBlockEvidence(number, blk.Hash(), hdr.ReceiptHash)
	if err != nil {
		return fmt.Errorf("build consensus evidence block %d: %w", number, err)
	}
	if err := rawdb.WriteConsensusEvidence(tx, number, ce); err != nil {
		return fmt.Errorf("write consensus evidence block %d: %w", number, err)
	}
	return nil
}

func (bc *BlockChain) headWriteContext() context.Context {
	if bc.ctx == nil || bc.ctx.Err() != nil {
		// The main block/state write may have already committed when node shutdown
		// cancels bc.ctx. Allow the short head/canonical finalization tx to finish.
		return context.Background()
	}
	return bc.ctx
}

// writeHeadBlock updates the canonical head block and its associated indexes.
func (bc *BlockChain) writeHeadBlock(tx kv.RwTx, blk block.IBlock) error {
	concreteBlock, castErr := requireConcreteBlock(blk, "unexpected block type")
	if castErr != nil {
		return castErr
	}
	blockNumber, numberErr := requireBlockNumber(concreteBlock, "block number unavailable")
	if numberErr != nil {
		return numberErr
	}
	var err error
	var notExternalTx bool
	if tx == nil {
		tx, err = bc.ChainDB.BeginRw(bc.headWriteContext())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		notExternalTx = true
	}

	rawdb.WriteHeadBlockHash(tx, blk.Hash())
	rawdb.WriteTxLookupEntries(tx, concreteBlock)

	if err = rawdb.WriteCanonicalHash(tx, blk.Hash(), blockNumber.Uint64()); err != nil {
		return err
	}

	if notExternalTx {
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	bc.currentBlock.Store(concreteBlock)
	headBlockGauge.Set(blockNumber.Uint64())
	n42HeadNumberGauge.Set(blockNumber.Uint64())
	headGasUsedGauge.Set(concreteBlock.GasUsed())
	headGasLimitGauge.Set(concreteBlock.GasLimit())
	headTransactionsGauge.Set(uint64(len(concreteBlock.Transactions())))
	nodeMetrics.SyncCurrentBlock.Set(blockNumber.Uint64())

	// Periodically decay the prefetch predictor to favor recent access patterns.
	if bc.prefetchPredictor != nil && blockNumber.Uint64()%100 == 0 {
		bc.prefetchPredictor.Decay(0.9)
	}

	return nil
}

// writeKnownBlock updates the head block with a known block
// and introduces chain reorg if necessary.
func (bc *BlockChain) writeKnownBlock(tx kv.RwTx, blk block.IBlock) error {
	var notExternalTx bool
	var err error
	if tx == nil {
		tx, err = bc.ChainDB.BeginRw(bc.ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		notExternalTx = true
	}

	current := bc.CurrentBlock()
	if blk.ParentHash() != current.Hash() {
		if err := bc.reorg(tx, current, blk); err != nil {
			return err
		}
	}
	if err = bc.writeHeadBlock(tx, blk); err != nil {
		return err
	}
	if notExternalTx {
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// executedState is what an executed block's state answers for its deferred
// result: the computed root and the EIP-7685 requests hash.
type executedState struct {
	root       types.Hash
	rootOK     bool
	requests   types.Hash
	requestsOK bool
}

func executedStateOf(ibs *state.IntraBlockState) executedState {
	var e executedState
	e.root, e.rootOK = ibs.LastIntermediateRoot()
	e.requests, e.requestsOK = ibs.BlockRequestsHash()
	return e
}

// executedResultForWrite is the deferred-execution result stored with blk:
// the root its execution computed on ibs, the receipts root and bloom of
// receipts, its gas figure and requests hash -- or the leader's build hint
// for the same block when its root agrees.
func (bc *BlockChain) executedResultForWrite(blk block.IBlock, hdr *block.Header, ibs *state.IntraBlockState, receipts []*block.Receipt, blockGas *uint64) (rawdb.ExecutedResult, error) {
	return bc.executedResultFrom(blk, hdr, executedStateOf(ibs), receipts, blockGas, nil)
}

// executedResultFrom is executedResultForWrite with the state's answers read
// already, taking the receipts part from future when it is for this block
// (nil derives it here).
func (bc *BlockChain) executedResultFrom(blk block.IBlock, hdr *block.Header, own executedState, receipts []*block.Receipt, blockGas *uint64, future *receiptsResultFuture) (rawdb.ExecutedResult, error) {
	number := hdr.Number.Uint64()
	if !own.rootOK {
		return rawdb.ExecutedResult{}, fmt.Errorf("deferred execution: block %d has no computed root to store", number)
	}
	// The leader's build already computed this block's result (the
	// receipts root and bloom over every receipt): the same state and
	// the same receipts. Take it when its root agrees; otherwise
	// derive it here as a follower does.
	result, hinted := bc.takeExecutedResultHint(blk.Hash())
	if hinted && result.Root == own.root {
		return result, nil
	}
	gasUsed, err := executedGasForWrite(bc.chainConfig, hdr, receipts, blockGas, result, hinted)
	if err != nil {
		return rawdb.ExecutedResult{}, err
	}
	requestsHash, err := executedRequestsHashForWrite(bc.chainConfig, hdr, own.requests, own.requestsOK, result, hinted)
	if err != nil {
		return rawdb.ExecutedResult{}, err
	}
	if r, ok := future.resultFor(blk.Hash(), own.root, receipts); ok {
		r.GasUsed, r.RequestsHash = gasUsed, requestsHash
		return r, nil
	}
	return ExecutedResultFor(bc.chainConfig, number, own.root, receipts, gasUsed, requestsHash), nil
}

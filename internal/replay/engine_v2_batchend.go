// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Pieces of the end-of-batch persistence of replay v2 (processBatchV2) that
// the profile-1 tail block (engine_v2_p1tail.go) writes the same way.

package replay

import (
	"encoding/binary"
	"fmt"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// qmdbBind returns the run's QMDB root computer bound to dstTx, loading it
// from the target on first use. The computer lives across batches; its cold
// reader, index and history journal are re-pointed at each batch's tx.
func (e *EngineV2) qmdbBind(dstTx kv.RwTx) (*commitment.QMDBRootComputer, error) {
	// QMDB path — append-only twig forest (Blake3, position-addressed).
	// In-memory across batches; the root is history-dependent, so resume
	// reloads the exact forest from the persisted entry log (not a rebuild
	// from the key set). kv.RwTx satisfies qmdb.Putter/Getter directly.
	if e.qmdbRC == nil {
		rc := commitment.NewQMDBRootComputer()
		// Back the live-key index with MDBX (persistent, off-heap) BEFORE
		// LoadFrom so reload trusts the on-disk index + twig roots instead
		// of rescanning the whole entry log.
		rc.UseMDBXIndex(dstTx)
		if err := rc.LoadFrom(dstTx); err != nil {
			return nil, fmt.Errorf("QMDB reload: %w", err)
		}
		rc.SetCold(dstTx)
		rc.EvictFlushed() // free the freshly-loaded window (already on disk)
		if e.cfg.QMDBUndoWindow > 0 {
			// Capture per-block undo records (slot deactivations + cursor
			// watermark) so eth_getProof can serve the last N heights.
			rc.EnableUndoRecording()
		}
		if e.cfg.QMDBHistory {
			// Journal the FULL-history layer (death stamps, key versions,
			// top band) for any-height ProofAtHeight. Archival mode.
			rc.EnableHistory(dstTx)
		}
		e.qmdbRC = rc
	}
	rc := e.qmdbRC
	// Re-point the cold reader and index at THIS batch's tx (the prior
	// batch's tx is rolled back); faults/index reads use committed data.
	rc.SetCold(dstTx)
	rc.SetIndexTx(dstTx)
	rc.SetHistoryTx(dstTx)
	return rc, nil
}

// writeHeadPointers points the head block and head header at the canonical
// block number and, on a QMDB target, advances the applied marker with it.
// Nothing is written when number has no canonical hash.
func writeHeadPointers(dstTx kv.RwTx, number uint64, useQMDB bool) error {
	lastHash, err := rawdb.ReadCanonicalHash(dstTx, number)
	if err != nil || lastHash == (types.Hash{}) {
		return nil
	}
	rawdb.WriteHeadBlockHash(dstTx, lastHash)
	rawdb.WriteHeadHeaderHash(dstTx, lastHash)
	// Genesis init leaves the QMDB applied marker at block 0. A node
	// that boots from this target sees PlainState at the head but the
	// marker at 0, takes it for a half-healed discontinuity and rolls
	// the canonical head back to genesis. Advance it with the head, in
	// the same transaction as the state it describes.
	if useQMDB {
		if err := rawdb.WriteQMDBApplied(dstTx, number, lastHash); err != nil {
			return fmt.Errorf("write qmdb applied marker: %w", err)
		}
	}
	return nil
}

// writeReplayChainHead records the target chain head (gap blocks included)
// in table, where a resumed run reads it.
func writeReplayChainHead(dstTx kv.RwTx, table string, number uint64) error {
	var headBuf [8]byte
	binary.BigEndian.PutUint64(headBuf[:], number)
	if err := dstTx.Put(table, []byte("replay_chain_head"), headBuf[:]); err != nil {
		return fmt.Errorf("write replay chain head: %w", err)
	}
	return nil
}

// flushQMDB persists the QMDB forest at version (the target head) and
// returns the bytes written.
func flushQMDB(dstTx kv.RwTx, rc *commitment.QMDBRootComputer, version uint64) (int, error) {
	// QMDB: persist the positional entry log + twig meta (sequential
	// appends) so a cross-process restart can reload the exact forest.
	// FlushTo also writes "root"/"nextSlot" into QMDBMeta.
	bytesW, err := rc.FlushTo(dstTx)
	if err != nil {
		return 0, fmt.Errorf("QMDB flush: %w", err)
	}
	// Offline batch tool: a failed batch aborts the whole run and
	// resume reloads from disk, so adopt the flush cursor eagerly
	// (no rollback-with-live-tree path to protect).
	rc.CommitFlushed()
	// Evict the just-flushed entries from RAM (recoverable from the cold
	// reader = this tx's persisted log). Bounds resident memory to the
	// unflushed window instead of O(history).
	rc.EvictFlushed()
	var verBuf [8]byte
	binary.BigEndian.PutUint64(verBuf[:], version)
	if err := dstTx.Put(modules.QMDBMeta, []byte("version"), verBuf[:]); err != nil {
		return 0, fmt.Errorf("write QMDB version: %w", err)
	}
	return bytesW, nil
}

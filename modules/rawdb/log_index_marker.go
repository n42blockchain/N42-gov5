// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"encoding/binary"
	"fmt"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// logIndexedFromKey (in DatabaseInfo) holds the lowest block number from
// which the log index (LogAddressIndex / LogTopicIndex) is complete: every
// block >= the marker that has logs is in the index, blocks below it may not
// be. It lives in DatabaseInfo next to the other single-value layout markers
// (EarliestBlock, historyIndexedThrough, the snapshot pivot), so no new table
// and no migration are needed.
//
// An ABSENT marker means the index covers nothing: an old datadir whose
// history was written without the index (replay-v2 before it wrote the
// index, a snapshot import) is then read by scanning receipts, which is
// correct without migrating anything.
//
// The marker is written once and never moved: every writer that keeps the
// index calls MarkLogIndexedFrom with the block it is indexing, in the same
// transaction as that block's index rows, and only the first call stores a
// value. Writers index blocks in ascending order from that point on, so
// "set once" is exact; lowering the marker when an older range is indexed
// later is deliberately not supported (a backfill would have to prove the
// range below is contiguous first).
//
// Shared by the live insert path (internal/blockchain_write.go) and the
// replay-v2 writers (internal/replay): keep this key and codec in this one
// file.
var logIndexedFromKey = []byte("logIndexedFrom")

// ReadLogIndexedFrom returns the marker; ok is false when it was never
// written, which callers must treat as "the index covers no block".
func ReadLogIndexedFrom(tx kv.Getter) (from uint64, ok bool, err error) {
	v, err := tx.GetOne(modules.DatabaseInfo, logIndexedFromKey)
	if err != nil {
		return 0, false, err
	}
	if len(v) == 0 {
		return 0, false, nil
	}
	if len(v) != 8 {
		return 0, false, fmt.Errorf("invalid log index marker length %d, want 8", len(v))
	}
	return binary.BigEndian.Uint64(v), true, nil
}

// MarkLogIndexedFrom records blockNum as the start of log index coverage if
// no marker exists yet, and does nothing otherwise. Call it in the same
// transaction that writes blockNum's index rows (or decides it has none).
func MarkLogIndexedFrom(tx kv.RwTx, blockNum uint64) error {
	v, err := tx.GetOne(modules.DatabaseInfo, logIndexedFromKey)
	if err != nil {
		return err
	}
	if len(v) != 0 {
		return nil
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], blockNum)
	return tx.Put(modules.DatabaseInfo, logIndexedFromKey, b[:])
}

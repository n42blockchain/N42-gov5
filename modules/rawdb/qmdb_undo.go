// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"encoding/binary"
	"fmt"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
)

// WriteQMDBUndo persists one block's QMDB undo record (the sliding-window
// historical-proof data; see lib/qmdb/undo.go).
func WriteQMDBUndo(tx kv.Putter, blockNum uint64, undo *qmdb.BlockUndo) error {
	var key [8]byte
	binary.BigEndian.PutUint64(key[:], blockNum)
	return tx.Put(modules.QMDBUndoWindow, key[:], undo.Marshal())
}

// ReadQMDBUndo returns one block's undo record, nil if there is none.
func ReadQMDBUndo(tx kv.Getter, blockNum uint64) (*qmdb.BlockUndo, error) {
	var key [8]byte
	binary.BigEndian.PutUint64(key[:], blockNum)
	v, err := tx.GetOne(modules.QMDBUndoWindow, key[:])
	if err != nil || v == nil {
		return nil, err
	}
	u, err := qmdb.UnmarshalBlockUndo(v)
	if err != nil {
		return nil, fmt.Errorf("qmdb undo block %d: %w", blockNum, err)
	}
	return u, nil
}

// ReadQMDBUndos loads the consecutive undo records for blocks (target, head] —
// oldest first, exactly the shape qmdb.Tree.ProofAt expects. Returns nil (no
// error) if any block in the range is missing: the window does not reach back
// to the target.
func ReadQMDBUndos(tx kv.Getter, target, head uint64) ([]*qmdb.BlockUndo, error) {
	if target >= head {
		return nil, fmt.Errorf("qmdb undo: target %d not below head %d", target, head)
	}
	out := make([]*qmdb.BlockUndo, 0, head-target)
	for b := target + 1; b <= head; b++ {
		u, err := ReadQMDBUndo(tx, b)
		if err != nil {
			return nil, err
		}
		if u == nil {
			return nil, nil // window gap — target is out of reach
		}
		out = append(out, u)
	}
	return out, nil
}

// FirstQMDBUndoBlock returns the oldest block that still has an undo record.
func FirstQMDBUndoBlock(tx kv.Tx) (uint64, bool, error) {
	c, err := tx.Cursor(modules.QMDBUndoWindow)
	if err != nil {
		return 0, false, err
	}
	defer c.Close()
	k, _, err := c.First()
	if err != nil || len(k) != 8 {
		return 0, false, err
	}
	return binary.BigEndian.Uint64(k), true, nil
}

// qmdbAppliedKey tracks the head of the APPLIED chain — the block whose state
// the world state (PlainState + QMDB tree) currently reflects. Distinct from
// the canonical head: under HotStuff, canonicalization is commit-driven and
// lags, while speculative imports move the applied head immediately. The
// sibling-switch unwind reverts applied blocks until the applied head equals
// the incoming block's parent.
var qmdbAppliedKey = []byte("qmdbAppliedHead")

// WriteQMDBApplied records the applied-chain head (num || hash).
func WriteQMDBApplied(tx kv.Putter, blockNum uint64, hash [32]byte) error {
	v := make([]byte, 8+32)
	binary.BigEndian.PutUint64(v[:8], blockNum)
	copy(v[8:], hash[:])
	return tx.Put(modules.DatabaseInfo, qmdbAppliedKey, v)
}

// ReadQMDBApplied returns the applied-chain head. An absent marker has ok=false;
// a nonempty malformed marker is an error, never evidence of a fresh database.
func ReadQMDBApplied(tx kv.Getter) (blockNum uint64, hash [32]byte, ok bool, err error) {
	v, err := tx.GetOne(modules.DatabaseInfo, qmdbAppliedKey)
	if err != nil || len(v) == 0 {
		return 0, hash, false, err
	}
	if len(v) != 8+32 {
		return 0, hash, false, fmt.Errorf("invalid QMDB applied marker length %d, want 40", len(v))
	}
	copy(hash[:], v[8:40])
	return binary.BigEndian.Uint64(v[:8]), hash, true, nil
}

// PruneQMDBUndoBelow deletes undo records for blocks below keepFrom, bounding
// the window's storage.
func PruneQMDBUndoBelow(tx kv.RwTx, keepFrom uint64) error {
	c, err := tx.RwCursor(modules.QMDBUndoWindow)
	if err != nil {
		return err
	}
	defer c.Close()
	for k, _, err := c.First(); k != nil; k, _, err = c.Next() {
		if err != nil {
			return err
		}
		if len(k) == 8 && binary.BigEndian.Uint64(k) >= keepFrom {
			break // keys are big-endian ordered; everything from here on stays
		}
		if err := c.DeleteCurrent(); err != nil {
			return err
		}
	}
	return nil
}

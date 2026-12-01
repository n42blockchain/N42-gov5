// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Snapshot pivot marker (CP1 section 7). A node installed from a snapshot
// bundle records the pivot P and the hash of block P+1 so the RPC layer can
// report what history the node holds. The absence of the marker means the
// node was synced from genesis.

package rawdb

import (
	"encoding/binary"
	"fmt"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

var snapshotPivotKey = []byte("SnapshotPivot")

// snapshotAncestorHeaders is how many headers at and below the pivot a
// snapshot install stores (the 256 hashes BLOCKHASH can read).
const snapshotAncestorHeaders = 256

// SnapshotBounds is the lowest history a snapshot-installed node holds. All
// fields are zero for a genesis-synced node.
type SnapshotBounds struct {
	Number      uint64     // first block with a body and receipts (P+1)
	NumberHash  types.Hash // hash of block Number
	StateFrom   uint64     // first block whose state is readable (P)
	HeadersFrom uint64     // first real header, max(P-255, 1)
}

// IsSnapshot reports whether the bounds describe a snapshot-installed node.
func (b SnapshotBounds) IsSnapshot() bool { return b.Number != 0 }

// SnapshotBoundsFor derives the bounds from the pivot P and the hash of P+1.
func SnapshotBoundsFor(pivot uint64, nextHash types.Hash) SnapshotBounds {
	from := uint64(1)
	if pivot+1 > snapshotAncestorHeaders {
		from = pivot + 1 - snapshotAncestorHeaders
	}
	return SnapshotBounds{Number: pivot + 1, NumberHash: nextHash, StateFrom: pivot, HeadersFrom: from}
}

// WriteSnapshotPivot records the pivot number and the hash of block pivot+1.
func WriteSnapshotPivot(tx kv.Putter, pivot uint64, nextHash types.Hash) error {
	v := make([]byte, 8+32)
	binary.BigEndian.PutUint64(v[:8], pivot)
	copy(v[8:], nextHash[:])
	return tx.Put(modules.DatabaseInfo, snapshotPivotKey, v)
}

// ReadSnapshotBounds returns the bounds of a snapshot-installed node; an
// absent marker yields the zero value (genesis-synced), ok=false.
func ReadSnapshotBounds(tx kv.Getter) (SnapshotBounds, bool, error) {
	v, err := tx.GetOne(modules.DatabaseInfo, snapshotPivotKey)
	if err != nil || len(v) == 0 {
		return SnapshotBounds{}, false, err
	}
	if len(v) != 8+32 {
		return SnapshotBounds{}, false, fmt.Errorf("invalid snapshot pivot marker length %d, want 40", len(v))
	}
	var h types.Hash
	copy(h[:], v[8:])
	return SnapshotBoundsFor(binary.BigEndian.Uint64(v[:8]), h), true, nil
}

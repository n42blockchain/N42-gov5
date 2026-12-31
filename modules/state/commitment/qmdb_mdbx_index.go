// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// MDBX-backed QMDB index (P3 memory tier 3). Implements qmdb.Index over an MDBX
// table (keyHash -> BE8(slot)), so the live-key map lives in the B+tree page
// cache instead of the Go heap and survives restarts without a rebuild. The live
// count is maintained in memory (cheap existence check on Put/Delete) and
// persisted to QMDBMeta["liveCount"] so a resumed process knows the key set size
// without scanning.

package commitment

import (
	"encoding/binary"
	"fmt"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
)

var qmdbLiveCountKey = []byte("liveCount")

// qmdbMDBXIndex implements qmdb.Index over modules.QMDBIndex. The tx is repointed
// at the current batch's RwTx each batch (like the cold reader); reads/writes are
// transactional with the rest of the batch (ACID rollback on crash).
//
// qmdb.Index has no errors, so the first one is kept in err and persistCount,
// which each flush calls, returns it. It is never cleared: after it the index
// and the tree above it can't be trusted.
type qmdbMDBXIndex struct {
	tx    kv.RwTx
	count int
	err   error
}

func (x *qmdbMDBXIndex) fail(op string, err error) {
	if err != nil && x.err == nil {
		x.err = fmt.Errorf("QMDB index %s: %w", op, err)
	}
}

// newQMDBMDBXIndex builds the index over tx and restores the persisted live count.
func newQMDBMDBXIndex(tx kv.RwTx) *qmdbMDBXIndex {
	x := &qmdbMDBXIndex{tx: tx}
	v, err := tx.GetOne(modules.QMDBMeta, qmdbLiveCountKey)
	x.fail("live count", err)
	if err == nil && len(v) >= 8 {
		x.count = int(binary.BigEndian.Uint64(v))
	}
	return x
}

func (x *qmdbMDBXIndex) setTx(tx kv.RwTx) { x.tx = tx }

func (x *qmdbMDBXIndex) Get(k qmdb.Hash) (uint64, bool) {
	v, err := x.tx.GetOne(modules.QMDBIndex, k[:])
	x.fail("read", err)
	if err != nil || len(v) == 0 {
		return 0, false
	}
	if len(v) != 8 {
		x.fail("read", fmt.Errorf("record of %d bytes", len(v)))
		return 0, false
	}
	return binary.BigEndian.Uint64(v), true
}

// GetChecked is used by error-aware execution reads. An unreadable or malformed
// index record cannot stand in for an absent account/storage key.
func (x *qmdbMDBXIndex) GetChecked(k qmdb.Hash) (uint64, bool, error) {
	v, err := x.tx.GetOne(modules.QMDBIndex, k[:])
	if err != nil {
		return 0, false, err
	}
	if len(v) == 0 {
		present, err := x.tx.Has(modules.QMDBIndex, k[:])
		if err != nil || !present {
			return 0, false, err
		}
	}
	if len(v) != 8 {
		return 0, false, fmt.Errorf("invalid QMDB index record length %d", len(v))
	}
	return binary.BigEndian.Uint64(v), true, nil
}

func (x *qmdbMDBXIndex) Put(k qmdb.Hash, slot uint64) {
	if _, existed := x.Get(k); !existed {
		x.count++
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], slot)
	x.fail("write", x.tx.Put(modules.QMDBIndex, k[:], b[:]))
}

func (x *qmdbMDBXIndex) Delete(k qmdb.Hash) {
	if _, existed := x.Get(k); existed {
		x.count--
		x.fail("delete", x.tx.Delete(modules.QMDBIndex, k[:]))
	}
}

func (x *qmdbMDBXIndex) Len() int { return x.count }

// persistCount writes the live count so a resumed process can size its key set
// (and so LoadFrom's rebuild-vs-fast-path decision is correct). It returns the first error of the
// index, with which the batch must not be committed.
func (x *qmdbMDBXIndex) persistCount() error {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(x.count))
	x.fail("live count", x.tx.Put(modules.QMDBMeta, qmdbLiveCountKey, b[:]))
	return x.err
}

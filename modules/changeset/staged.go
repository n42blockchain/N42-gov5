// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package changeset

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// Deferred history during range catch-up.
//
// A node far behind the head imports its catch-up range with the changesets
// STAGED: each block's account and storage changes go into one
// modules.ChangeSetStaged row (a single sequential put) instead of thousands
// of AccountChangeSet/StorageChangeSet DupSort rows plus the history index
// read-modify-writes. A background backfill later moves the staged rows into
// the canonical tables and builds the index, in block order.
//
// This is node-local bookkeeping: nothing here feeds roots, receipts or votes.
// Two durable records describe the incomplete range, both written in the same
// transaction as the data they describe:
//
//   - the staged rows themselves (the changesets not yet in the canonical
//     tables), and
//   - the history lag marker [from, to]: blocks whose changesets have not been
//     folded into AccountsHistory/StorageHistory yet. The index is built in
//     block order (its chunking depends on it), so once a lag exists every
//     later block's index update is deferred too until the backfill catches
//     the head and clears the marker.
//
// While either exists, historical state is not available: a lookup "first
// change after N" that misses an unindexed block silently returns a later
// value. Callers refuse with ErrHistoryNotYetAvailable instead.

// ErrHistoryNotYetAvailable is returned for historical state (and the snapshot
// ranges built on it) while the deferred history backfill has not finished.
var ErrHistoryNotYetAvailable = errors.New("history not yet available")

var historyLagKey = []byte("historyLagRange")

// HistoryLag is the range of blocks whose history index entries are pending.
type HistoryLag struct {
	From, To uint64
}

// ReadHistoryLag returns the pending history-index range, ok=false when the
// index is complete.
func ReadHistoryLag(tx kv.Getter) (HistoryLag, bool, error) {
	v, err := tx.GetOne(modules.DatabaseInfo, historyLagKey)
	if err != nil {
		return HistoryLag{}, false, err
	}
	if len(v) != 16 {
		return HistoryLag{}, false, nil
	}
	return HistoryLag{From: binary.BigEndian.Uint64(v[:8]), To: binary.BigEndian.Uint64(v[8:])}, true, nil
}

// WriteHistoryLag records the pending history-index range.
func WriteHistoryLag(tx kv.Putter, lag HistoryLag) error {
	var v [16]byte
	binary.BigEndian.PutUint64(v[:8], lag.From)
	binary.BigEndian.PutUint64(v[8:], lag.To)
	return tx.Put(modules.DatabaseInfo, historyLagKey, v[:])
}

// DeleteHistoryLag clears the marker: the index is complete.
func DeleteHistoryLag(tx kv.Deleter) error {
	return tx.Delete(modules.DatabaseInfo, historyLagKey)
}

// ExtendHistoryLag adds block n to the pending range (creating it if absent).
func ExtendHistoryLag(tx kv.RwTx, n uint64) error {
	lag, ok, err := ReadHistoryLag(tx)
	if err != nil {
		return err
	}
	if !ok {
		lag = HistoryLag{From: n, To: n}
	} else {
		if n < lag.From {
			lag.From = n
		}
		lag.To = n
	}
	return WriteHistoryLag(tx, lag)
}

// EncodeStagedBlock packs one block's changesets into a staged row. The
// entries are the ChangeSet (key, value) pairs; RestoreStaged re-encodes them
// with EncodeAccounts/EncodeStorage, so the canonical rows it produces are the
// rows WriteChangeSets would have written.
func EncodeStagedBlock(accounts, storage *ChangeSet) []byte {
	size := 2 * binary.MaxVarintLen64
	for _, c := range accounts.Changes {
		size += len(c.Key) + len(c.Value) + binary.MaxVarintLen64
	}
	for _, c := range storage.Changes {
		size += len(c.Key) + len(c.Value) + binary.MaxVarintLen64
	}
	buf := make([]byte, 0, size)
	for _, cs := range []*ChangeSet{accounts, storage} {
		// The writer collects changes from a map: sort (as EncodeAccounts /
		// EncodeStorage do) so a block's staged row is one byte string.
		sort.Sort(cs)
		buf = binary.AppendUvarint(buf, uint64(len(cs.Changes)))
		for _, c := range cs.Changes {
			buf = append(buf, c.Key...)
			buf = binary.AppendUvarint(buf, uint64(len(c.Value)))
			buf = append(buf, c.Value...)
		}
	}
	return buf
}

// DecodeStagedBlock unpacks a staged row.
func DecodeStagedBlock(blob []byte) (accounts, storage *ChangeSet, err error) {
	accounts, storage = NewAccountChangeSet(), NewStorageChangeSet()
	for _, cs := range []*ChangeSet{accounts, storage} {
		n, w := binary.Uvarint(blob)
		if w <= 0 {
			return nil, nil, errors.New("staged changeset: bad count")
		}
		blob = blob[w:]
		ks := cs.KeySize()
		for i := uint64(0); i < n; i++ {
			if len(blob) < ks {
				return nil, nil, errors.New("staged changeset: truncated key")
			}
			key := blob[:ks]
			blob = blob[ks:]
			l, w := binary.Uvarint(blob)
			if w <= 0 || uint64(len(blob)-w) < l {
				return nil, nil, errors.New("staged changeset: truncated value")
			}
			blob = blob[w:]
			var val []byte
			if l > 0 {
				val = blob[:l]
			} else {
				val = []byte{}
			}
			blob = blob[l:]
			cs.Changes = append(cs.Changes, Change{Key: key, Value: val})
		}
	}
	if len(blob) != 0 {
		return nil, nil, errors.New("staged changeset: trailing bytes")
	}
	return accounts, storage, nil
}

// stagedTableAbsent reports a database opened without ChangeSetStaged (an
// older or foreign table set, e.g. a test database): nothing can be staged
// there, so readers and truncation treat it as empty. Transactions that
// cannot answer are assumed to have it.
func stagedTableAbsent(tx kv.Tx) bool {
	m, ok := tx.(interface{ ExistsBucket(string) (bool, error) })
	if !ok {
		return false
	}
	exists, err := m.ExistsBucket(modules.ChangeSetStaged)
	return err == nil && !exists
}

// WriteStaged stores block n's staged changesets.
func WriteStaged(tx kv.RwTx, n uint64, accounts, storage *ChangeSet) error {
	return tx.Put(modules.ChangeSetStaged, modules.EncodeBlockNumber(n), EncodeStagedBlock(accounts, storage))
}

// TruncateStaged removes staged rows at or after block from (a re-import of a
// height rewrites them, like Truncate for the canonical tables).
func TruncateStaged(tx kv.RwTx, from uint64) error {
	if stagedTableAbsent(tx) {
		return nil
	}
	c, err := tx.RwCursor(modules.ChangeSetStaged)
	if err != nil {
		return err
	}
	defer c.Close()
	for k, _, err := c.Seek(modules.EncodeBlockNumber(from)); k != nil; k, _, err = c.Seek(modules.EncodeBlockNumber(from)) {
		if err != nil {
			return err
		}
		if err := c.DeleteCurrent(); err != nil {
			return err
		}
	}
	return nil
}

// StagedRange returns the lowest and highest staged block, ok=false when none.
func StagedRange(tx kv.Tx) (from, to uint64, ok bool, err error) {
	if stagedTableAbsent(tx) {
		return 0, 0, false, nil
	}
	c, err := tx.Cursor(modules.ChangeSetStaged)
	if err != nil {
		return 0, 0, false, err
	}
	defer c.Close()
	k, _, err := c.First()
	if err != nil || len(k) != 8 {
		return 0, 0, false, err
	}
	from = binary.BigEndian.Uint64(k)
	k, _, err = c.Last()
	if err != nil || len(k) != 8 {
		return 0, 0, false, err
	}
	return from, binary.BigEndian.Uint64(k), true, nil
}

// RestoreStaged moves block n's staged row (if any) into AccountChangeSet and
// StorageChangeSet and deletes it. Rows go in with Put, not AppendDup: later
// blocks may already be in the tables. restored=false when n was not staged.
func RestoreStaged(tx kv.RwTx, n uint64) (restored bool, err error) {
	if stagedTableAbsent(tx) {
		return false, nil
	}
	key := modules.EncodeBlockNumber(n)
	blob, err := tx.GetOne(modules.ChangeSetStaged, key)
	if err != nil || blob == nil {
		return false, err
	}
	// The value points into the map; the puts below may move its page.
	blob = bytes.Clone(blob)
	accounts, storage, err := DecodeStagedBlock(blob)
	if err != nil {
		return false, fmt.Errorf("block %d: %w", n, err)
	}
	if err := CheckPackedForm(tx); err != nil {
		return false, err
	}
	if packed { // staged rows are in address order
		err = AppendPacks(n, accounts.Changes, func(k, v []byte) error {
			return tx.Put(modules.AccountChangePacks, k, v)
		})
	} else {
		err = EncodeAccounts(n, accounts, func(k, v []byte) error {
			return tx.Put(modules.AccountChangeSet, k, v)
		})
	}
	if err != nil {
		return false, err
	}
	if err := EncodeStorage(n, storage, func(k, v []byte) error {
		return tx.Put(modules.StorageChangeSet, k, v)
	}); err != nil {
		return false, err
	}
	return true, tx.Delete(modules.ChangeSetStaged, key)
}

// HistoryGap is the range over which this node's changesets or history index
// are incomplete because of deferred catch-up history.
type HistoryGap struct {
	From, To uint64
	Active   bool
}

// ReadHistoryGap combines the staged range and the history lag marker.
func ReadHistoryGap(tx kv.Tx) (HistoryGap, error) {
	var g HistoryGap
	if from, to, ok, err := StagedRange(tx); err != nil {
		return g, err
	} else if ok {
		g = HistoryGap{From: from, To: to, Active: true}
	}
	lag, ok, err := ReadHistoryLag(tx)
	if err != nil {
		return g, err
	}
	if ok {
		if !g.Active || lag.From < g.From {
			g.From = lag.From
		}
		if !g.Active || lag.To > g.To {
			g.To = lag.To
		}
		g.Active = true
	}
	return g, nil
}

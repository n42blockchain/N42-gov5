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
// ChangeSetWriter: StateWriter that accumulates per-block changesets.
// Holds accountChanges, storageChanges and a storageChanged flag map
// keyed by address. NewChangeSetWriterPlain binds an MDBX tx and
// block number for direct persistence; the plain in-memory constructor
// is used by tests. GetAccountChanges materializes a *changeset.ChangeSet
// via changeset.NewAccountChangeSet for encoding and flush.

package state

import (
	"bytes"
	"fmt"
	"os"
	"sort"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
)

// ChangeSetWriter is a mock StateWriter that accumulates changes in-memory into ChangeSets.
//
// db is held as kv.Tx (read-only) so per-block construction can pass an
// RoTx safely; methods that mutate MDBX (WriteChangeSets, WriteHistory)
// type-assert to kv.RwTx and return an error if the assertion fails.
// Per-block executor flow only uses db for cursor reads (in
// collectPreWipeSlots); the RwTx-needing paths are exercised exclusively
// by the genesis initializer which constructs the writer with a real
// kv.RwTx.
type ChangeSetWriter struct {
	db             kv.Tx
	historyAgg     *HistoryAggregator // batch-level history sink (nil = per-block writeIndex)
	accountChanges map[types.Address][]byte
	storageChanged map[types.Address]bool
	// storageChanges keys on the inline composite [addr(20)|slot(32)]
	// array rather than a string to avoid the per-WriteAccountStorage
	// alloc of string(compositeKey). EVM hot blocks call this 10K+
	// times each — the previous string-keyed design was the top
	// allocator in alloc profiles (21B/12h, ~30K allocs per block from
	// just this line).
	storageChanges map[[52]byte][]byte
	blockNumber    uint64
}

// ChangedCounts reports how many distinct accounts and storage slots this
// block changed. The count, not the byte volume, is what decides the cost of
// the commit: an account update is keyed by address, so 24,000 of them land on
// up to 24,000 separate B-tree leaves and every one of those pages is written.
// docs/QS_BLOCK_TIME_BUDGET.md measures 85 MB of device writes per block
// against ~2 MB of account data, and this is the quantity that number has to be
// divided by.
func (c *ChangeSetWriter) ChangedCounts() (accounts, storage int) {
	if c == nil {
		return 0, 0
	}
	return len(c.accountChanges), len(c.storageChanges)
}

func NewChangeSetWriter() *ChangeSetWriter {
	return &ChangeSetWriter{
		accountChanges: make(map[types.Address][]byte),
		storageChanged: make(map[types.Address]bool),
		storageChanges: make(map[[52]byte][]byte),
	}
}
func NewChangeSetWriterPlain(db kv.Tx, blockNumber uint64) *ChangeSetWriter {
	return &ChangeSetWriter{
		db:             db,
		accountChanges: make(map[types.Address][]byte),
		storageChanged: make(map[types.Address]bool),
		storageChanges: make(map[[52]byte][]byte),
		blockNumber:    blockNumber,
	}
}

func (w *ChangeSetWriter) GetAccountChanges() (*changeset.ChangeSet, error) {
	cs := changeset.NewAccountChangeSet()
	for address, val := range w.accountChanges {
		if err := cs.Add(types.CopyBytes(address[:]), val); err != nil {
			return nil, err
		}
	}
	return cs, nil
}
func (w *ChangeSetWriter) GetStorageChanges() (*changeset.ChangeSet, error) {
	cs := changeset.NewStorageChangeSet()
	for key, val := range w.storageChanges {
		k := key // copy so &k[0] doesn't alias the map's iteration variable
		if err := cs.Add(k[:], val); err != nil {
			return nil, err
		}
	}
	return cs, nil
}

func accountsEqual(a1, a2 *account.StateAccount) bool {
	if a1.Nonce != a2.Nonce {
		return false
	}
	if a1.Initialised != a2.Initialised {
		return false
	}
	if a1.Initialised && a1.Balance.Cmp(&a2.Balance) != 0 {
		return false
	}
	if a1.IsEmptyCodeHash() != a2.IsEmptyCodeHash() {
		return false
	}
	if !a1.IsEmptyCodeHash() && a1.CodeHash != a2.CodeHash {
		return false
	}
	return true
}

func (w *ChangeSetWriter) UpdateAccountData(address types.Address, original, account *account.StateAccount) error {
	// Emit an account changeset entry only when the account fields actually
	// changed (nonce / balance / codeHash). Storage-only mutations get their
	// own StorageChangeSet entries — duplicating them here as no-op
	// (oldVal==newVal) account entries was Erigon-style "all-touched-addrs"
	// indexing that reth dropped, and reth-style unwind works fine without
	// it (no account fields changed → nothing to restore on rollback).
	// Removing the duplicates roughly halves AccountChangeSets volume on
	// post-Constantinople blocks where most touches are SLOAD/SSTORE-only.
	if !accountsEqual(original, account) {
		// Reth-style: store full V2 (with CodeHash) directly. The historical
		// recovery via PlainContractCode lookup (Erigon omitHashes path) is no
		// longer needed because the changeset blob is self-contained.
		if original == nil || !original.Initialised {
			w.accountChanges[address] = []byte{}
		} else {
			w.accountChanges[address] = original.MarshalV2()
		}
	}
	return nil
}

func (w *ChangeSetWriter) UpdateAccountCode(address types.Address, codeHash types.Hash, code []byte) error {
	return nil
}

func (w *ChangeSetWriter) DeleteAccount(address types.Address, original *account.StateAccount) error {
	if original == nil || !original.Initialised {
		return nil
	}
	// Reth-style: full V2 (with CodeHash). See UpdateAccountData rationale.
	w.accountChanges[address] = original.MarshalV2()
	return nil
}

func (w *ChangeSetWriter) WriteAccountStorage(address types.Address, key types.Hash, original, value uint256.Int) error {
	if original == value {
		return nil
	}

	// Build composite key on the stack — no heap alloc for the key
	// itself or for a derived string (the previous design did both).
	var ck [52]byte
	copy(ck[:20], address[:])
	copy(ck[20:], key[:])

	// First-wins: if recordStorageWipe (SELFDESTRUCT+CREATE2 path) already
	// recorded the pre-block value for this slot, don't clobber it with the
	// post-create updateTrie's `original`, which is 0 for a newly-created
	// stateObject's blockOriginStorage (fresh map default) and thus loses
	// the true block-origin V_OLD. Without this guard, backward unwind past
	// a metamorphic block writes 0 instead of V_OLD.
	if _, exists := w.storageChanges[ck]; exists {
		w.storageChanged[address] = true
		return nil
	}

	bl := original.ByteLen()
	if bl > 32 {
		panic(fmt.Sprintf("ChangeSetWriter.WriteAccountStorage: original.ByteLen()=%d > 32 (addr=%x slot=%x blockNum=%d)",
			bl, address, key, w.blockNumber))
	}
	var v []byte
	if bl > 0 {
		v = make([]byte, bl)
		original.WriteToSlice(v)
	}
	w.storageChanges[ck] = v
	w.storageChanged[address] = true

	return nil
}

func (w *ChangeSetWriter) CreateContract(address types.Address) error {
	return nil
}

// recordStorageWipe adds (slot, old_value) entries to storageChanges for a
// contract being destroyed via SELFDESTRUCT, with first-wins semantics:
// entries already present (from an earlier SSTORE in the same block) are
// preserved, so the block-origin value wins over any post-SSTORE value.
//
// Without this, storageChanges would omit all slots that existed before the
// destruction but were not individually SSTORE'd in the same block, making
// backward unwind past a SELFDESTRUCT impossible. Mirrors reth's
// write_state_reverts wiped-storage enumeration.
func (w *ChangeSetWriter) recordStorageWipe(address types.Address, slots map[types.Hash][]byte) {
	if len(slots) == 0 {
		return
	}
	for slot, v := range slots {
		if len(v) > 32 {
			panic(fmt.Sprintf("ChangeSetWriter.recordStorageWipe: preWipe slot value len=%d > 32 (addr=%x slot=%x blockNum=%d src=collectPreWipeSlots)",
				len(v), address, slot, w.blockNumber))
		}
		var ck [52]byte
		copy(ck[:20], address[:])
		copy(ck[20:], slot[:])
		if _, exists := w.storageChanges[ck]; exists {
			continue
		}
		cp := make([]byte, len(v))
		copy(cp, v)
		w.storageChanges[ck] = cp
	}
	w.storageChanged[address] = true
}

func (w *ChangeSetWriter) WriteChangeSets() error {
	rwTx, ok := w.db.(kv.RwTx)
	if !ok {
		return fmt.Errorf("WriteChangeSets requires a kv.RwTx; got %T", w.db)
	}
	if changeset.Packed() {
		acct, stor, err := w.EncodeChangeSets()
		if err != nil {
			return err
		}
		return AppendChangeSetRows(rwTx, acct, stor)
	}
	accountChanges, err := w.GetAccountChanges()
	if err != nil {
		return err
	}
	if err = changeset.Mapper[modules.AccountChangeSet].Encode(w.blockNumber, accountChanges, func(k, v []byte) error {
		return rwTx.AppendDup(modules.AccountChangeSet, k, v)
	}); err != nil {
		return err
	}

	storageChanges, err := w.GetStorageChanges()
	if err != nil {
		return err
	}
	if storageChanges.Len() == 0 {
		return nil
	}
	return changeset.Mapper[modules.StorageChangeSet].Encode(w.blockNumber, storageChanges, func(k, v []byte) error {
		return rwTx.AppendDup(modules.StorageChangeSet, k, v)
	})
}

// WriteStagedChangeSets stores this block's changesets as one staged row
// (changeset.WriteStaged) instead of the canonical DupSort rows: the deferred
// catch-up history path. The background backfill restores them later.
func (w *ChangeSetWriter) WriteStagedChangeSets() error {
	rwTx, ok := w.db.(kv.RwTx)
	if !ok {
		return fmt.Errorf("WriteStagedChangeSets requires a kv.RwTx; got %T", w.db)
	}
	accountChanges, err := w.GetAccountChanges()
	if err != nil {
		return err
	}
	storageChanges, err := w.GetStorageChanges()
	if err != nil {
		return err
	}
	return changeset.WriteStaged(rwTx, w.blockNumber, accountChanges, storageChanges)
}

// SetHistoryAggregator routes WriteHistory into a batch-level aggregator
// instead of the per-block read-modify-write (see HistoryAggregator).
func (w *ChangeSetWriter) SetHistoryAggregator(agg *HistoryAggregator) { w.historyAgg = agg }

func (w *ChangeSetWriter) WriteHistory() error {
	accountChanges, err := w.GetAccountChanges()
	if err != nil {
		return err
	}
	storageChanges, err := w.GetStorageChanges()
	if err != nil {
		return err
	}
	// Batch mode: accumulate (key, block) in memory; the engine flushes once per
	// batch — one bitmap round-trip per distinct key instead of per key-block.
	if w.historyAgg != nil {
		w.historyAgg.AddChanges(w.blockNumber, accountChanges, modules.AccountsHistory)
		w.historyAgg.AddChanges(w.blockNumber, storageChanges, modules.StorageHistory)
		return nil
	}
	rwTx, ok := w.db.(kv.RwTx)
	if !ok {
		return fmt.Errorf("WriteHistory requires a kv.RwTx; got %T", w.db)
	}
	if err = writeIndex(w.blockNumber, accountChanges, modules.AccountsHistory, rwTx); err != nil {
		return err
	}
	return writeIndex(w.blockNumber, storageChanges, modules.StorageHistory, rwTx)
}

func (w *ChangeSetWriter) PrintChangedAccounts() {
	fmt.Println("Account Changes")
	for k := range w.accountChanges {
		fmt.Println(hexutil.Encode(k.Bytes()))
	}
	fmt.Println("------------------------------------------")
}

// ChangeSetRow is one encoded changeset row: the key and value
// WriteChangeSets appends.
type ChangeSetRow struct{ K, V []byte }

// EncodeChangeSets returns the rows WriteChangeSets appends, in its order,
// without a transaction: the ordered writer encodes them before the block's
// write transaction opens (docs/QS_MULTI_MILLION_DESIGN.md P11).
func (w *ChangeSetWriter) EncodeChangeSets() (acct, stor []ChangeSetRow, err error) {
	accountChanges, err := w.GetAccountChanges()
	if err != nil {
		return nil, nil, err
	}
	acct = make([]ChangeSetRow, 0, accountChanges.Len())
	if changeset.Packed() {
		sort.Sort(accountChanges)
		err = changeset.AppendPacks(w.blockNumber, accountChanges.Changes, func(k, v []byte) error {
			acct = append(acct, ChangeSetRow{K: k, V: v})
			return nil
		})
	} else if err = changeset.Mapper[modules.AccountChangeSet].Encode(w.blockNumber, accountChanges, func(k, v []byte) error {
		acct = append(acct, ChangeSetRow{K: k, V: v})
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if err != nil {
		return nil, nil, err
	}
	if stor, err = w.encodeStorageChanges(); err != nil {
		return nil, nil, err
	}
	return acct, stor, nil
}

// encodeStorageChanges is EncodeChangeSets' storage part; nil without changes.
func (w *ChangeSetWriter) encodeStorageChanges() ([]ChangeSetRow, error) {
	storageChanges, err := w.GetStorageChanges()
	if err != nil {
		return nil, err
	}
	if storageChanges.Len() == 0 {
		return nil, nil
	}
	stor := make([]ChangeSetRow, 0, storageChanges.Len())
	if err = changeset.Mapper[modules.StorageChangeSet].Encode(w.blockNumber, storageChanges, func(k, v []byte) error {
		stor = append(stor, ChangeSetRow{K: k, V: v})
		return nil
	}); err != nil {
		return nil, err
	}
	return stor, nil
}

// AppendChangeSetRows appends rows from EncodeChangeSets, as WriteChangeSets
// does.
func AppendChangeSetRows(tx kv.RwTx, acct, stor []ChangeSetRow) error {
	if changeset.Packed() {
		for _, r := range acct {
			if err := tx.Put(modules.AccountChangePacks, r.K, r.V); err != nil {
				return err
			}
		}
	} else if err := appendDupRows(tx, modules.AccountChangeSet, acct); err != nil {
		return err
	}
	return appendDupRows(tx, modules.StorageChangeSet, stor)
}

// appendDupRows appends rows to a DupSort table through one cursor.
func appendDupRows(tx kv.RwTx, table string, rows []ChangeSetRow) error {
	if len(rows) == 0 {
		return nil
	}
	c, err := tx.RwCursorDupSort(table)
	if err != nil {
		return err
	}
	defer c.Close()
	if chgSetAppend {
		ok, err := chgSetAppendable(c, rows)
		if err != nil {
			return err
		}
		if ok {
			for _, r := range rows {
				if err := c.Append(r.K, r.V); err != nil {
					return err
				}
			}
			return nil
		}
	}
	for _, r := range rows {
		if err := c.AppendDup(r.K, r.V); err != nil {
			return err
		}
	}
	return nil
}

// chgSetAppend is N42_CHGSET_APPEND (default off, r58a). With it on,
// appendDupRows puts rows with the cursor's Append -- MDBX_APPEND |
// MDBX_APPENDDUP on a DupSort table -- instead of AppendDup (MDBX_APPENDDUP
// alone): the key goes in after the table's last key without a seek from
// the root. Measured on an MDBX changeset table, an account changeset's
// ~24k dups under one block key: ~560 vs ~650 ns a row. It is taken only
// when that is provably the same insert: the rows strictly ascending as
// (key, value) pairs, and the first key above every key already in the
// table. Anything else takes the AppendDup path, which is what ran before.
var chgSetAppend = os.Getenv("N42_CHGSET_APPEND") == "1"

// SetChgSetAppendForTest switches chgSetAppend and returns the restore.
func SetChgSetAppendForTest(on bool) func() {
	prev := chgSetAppend
	chgSetAppend = on
	return func() { chgSetAppend = prev }
}

// chgSetAppendable reports whether rows can be put with MDBX_APPEND into
// c's table: strictly ascending (key, value) pairs, keys non-decreasing,
// and the first key greater than the table's last key.
func chgSetAppendable(c kv.RwCursorDupSort, rows []ChangeSetRow) (bool, error) {
	for i := 1; i < len(rows); i++ {
		switch cmp := bytes.Compare(rows[i-1].K, rows[i].K); {
		case cmp > 0:
			return false, nil
		case cmp == 0 && bytes.Compare(rows[i-1].V, rows[i].V) >= 0:
			return false, nil
		}
	}
	last, _, err := c.Last()
	if err != nil {
		return false, err
	}
	return last == nil || bytes.Compare(last, rows[0].K) < 0, nil
}

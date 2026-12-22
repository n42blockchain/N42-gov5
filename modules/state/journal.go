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
// Journal of reversible state modifications for IntraBlockState.
// journalEntry is the common interface with revert and dirtied hooks.
// journal stores entries plus a dirties map counting per-address edit
// hits so reverts can efficiently prune dirty-account tracking.
// append inserts a new entry and increments the dirty counter; revert
// walks entries from a snapshot index back, invoking each revert hook.

package state

import (
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// journalEntry is a modification entry in the state change journal that can be
// reverted on demand.
type journalEntry interface {
	// revert undoes the changes introduced by this journal entry.
	revert(*IntraBlockState)

	// dirtied returns the Ethereum address modified by this journal entry.
	dirtied() *types.Address
}

// journal contains the list of state modifications applied since the last state
// commit. These are tracked to be able to be reverted in case of an execution
// exception or revertal request.
type journal struct {
	entries []journalRecord       // Current changes tracked by the journal, by value
	dirties map[types.Address]int // Dirty accounts and the number of changes
}

// newJournal create a new initialized journal.
func newJournal() *journal {
	return &journal{
		dirties: make(map[types.Address]int),
	}
}

// push inserts a change record at the end of the journal. Call sites build
// the entry struct and hand over its record(); the record is copied by value,
// so the hot path does not allocate. See journal_record.go.
func (j *journal) push(rec journalRecord) {
	j.entries = append(j.entries, rec)
	if rec.dirties {
		j.dirties[rec.addr]++
	}
}

// append is the interface-taking form, retained for callers outside the hot
// path. It boxes; do not use it where push will do.
func (j *journal) append(entry journalEntry) {
	switch e := entry.(type) {
	case interface{ record() journalRecord }:
		j.push(e.record())
	default:
		panic("journal: entry type has no record form")
	}
}

// revert undoes a batch of journalled modifications along with any reverted
// dirty handling too.
func (j *journal) revert(statedb *IntraBlockState, snapshot int) {
	for i := len(j.entries) - 1; i >= snapshot; i-- {
		rec := &j.entries[i]
		// Undo the changes made by the operation
		rec.revert(statedb)

		// Drop any dirty tracking induced by the change
		if rec.dirties {
			if j.dirties[rec.addr]--; j.dirties[rec.addr] == 0 {
				delete(j.dirties, rec.addr)
			}
		}
	}
	// Release references held by reverted records so a reverted *stateObject
	// or code slice is not pinned by the journal's spare capacity.
	for i := snapshot; i < len(j.entries); i++ {
		j.entries[i].ref = nil
	}
	j.entries = j.entries[:snapshot]
}

// dirty explicitly sets an address to dirty, even if the change entries would
// otherwise suggest it as clean. This method is an ugly hack to handle the RIPEMD
// precompile consensus exception.
func (j *journal) dirty(addr types.Address) {
	j.dirties[addr]++
}

// length returns the current number of entries in the journal.
func (j *journal) length() int {
	return len(j.entries)
}

// reset clears the journal for reuse without allocating a new map.
// The backing array of entries is kept (cap preserved) and the
// dirties map is cleared in-place via Go 1.21+ clear().
func (j *journal) reset() {
	for i := range j.entries {
		j.entries[i].ref = nil
	}
	j.entries = j.entries[:0]
	// Reallocate dirties: it's iterated by IBS.FinalizeTx via
	// sortedAddresses every tx, and Go's clear() leaves the bucket
	// array sized to the historical high-water mark — pprof showed
	// matchFull at 27% of CPU because a single heavy block had
	// inflated buckets that every subsequent FinalizeTx scanned in
	// full. A map that stayed small is cleared and kept: transactions
	// touch a handful of accounts, and this ran twice per transaction
	// (FinalizeTx and the Block-STM worker's Reset).
	j.dirties = reuseMap(j.dirties)
}

type (
	// Changes to the account trie.
	createObjectChange struct {
		account *types.Address
	}
	resetObjectChange struct {
		account *types.Address
		prev    *stateObject
	}
	selfdestructChange struct {
		account     *types.Address
		prev        bool // whether account had already selfdestructed
		prevbalance uint256.Int
	}

	// Changes to individual accounts.
	balanceChange struct {
		account *types.Address
		prev    uint256.Int
	}
	// balanceIncrease records one credit to a not-yet-loaded account's
	// pending increase. prev is the accumulated increase before the credit;
	// the revert restores it (the sum saturates, so subtracting is wrong).
	balanceIncrease struct {
		account *types.Address
		prev    uint256.Int
	}
	// balanceIncreaseTransfer records folding a pending increase into a
	// state object. prev is the object's balance before the fold.
	balanceIncreaseTransfer struct {
		account *types.Address
		bi      *BalanceIncrease
		prev    uint256.Int
	}
	nonceChange struct {
		account *types.Address
		prev    uint64
	}
	storageChange struct {
		account  *types.Address
		key      types.Hash
		prevalue uint256.Int
	}
	fakeStorageChange struct {
		account  *types.Address
		key      types.Hash
		prevalue uint256.Int
	}
	codeChange struct {
		account  *types.Address
		prevcode []byte
		prevhash types.Hash
	}

	// Changes to other state values.
	refundChange struct {
		prev uint64
	}
	addLogChange struct {
		txhash types.Hash
	}
	touchChange struct {
		account *types.Address
	}
	// Changes to the access list. Stored by value (20B addr / 32B hash)
	// rather than pointer: the pointer form forced &addr / &slot to
	// escape from the caller's stack frame, and a by-value copy is
	// cheaper than the heap alloc + GC scan it would replace.
	accessListAddAccountChange struct {
		address types.Address
	}
	accessListAddSlotChange struct {
		address types.Address
		slot    types.Hash
	}

	// EIP-1153: Transient storage changes
	transientStorageChange struct {
		account  *types.Address
		key      types.Hash
		prevalue uint256.Int
	}

	// storageWipeChange records a NEW entry into storageWipes. Previously,
	// storageWipes was indirectly managed by createObjectChange,
	// resetObjectChange and selfdestructChange all inferring "did I add
	// this?" from local predicates. When multiple operations in the same
	// tx set storageWipes for the same address (e.g., SELFDESTRUCT then
	// CREATE2, or CREATE + later SELFDESTRUCT), reverting ONE of them
	// would incorrectly delete the wipe that another operation owned →
	// subsequent blocks saw stale storage for the address → Istanbul
	// SSTORE took the wrong refund path → 15K gas mismatch vs geth.
	//
	// The fix: any operation that ADDS a fresh entry to storageWipes
	// appends this journal change. On revert, only the operation that
	// added it removes it. Operations that found storageWipes already
	// set don't append (no-op) and therefore their revert doesn't touch
	// storageWipes.
	storageWipeAddChange struct {
		account *types.Address
	}
)

func (ch createObjectChange) revert(s *IntraBlockState) {
	delete(s.stateObjects, *ch.account)
	delete(s.stateObjectsDirty, *ch.account)
	s.lastObj = nil
	// storageWipes is no longer implicitly managed here — see
	// storageWipeAddChange. If this createObjectChange also added a fresh
	// storageWipes entry, a paired storageWipeAddChange was journaled.
}

func (ch createObjectChange) dirtied() *types.Address {
	return ch.account
}

func (ch resetObjectChange) revert(s *IntraBlockState) {
	s.setStateObject(*ch.account, ch.prev)
	// storageWipes no longer inferred here — see storageWipeAddChange.
}

func (ch resetObjectChange) dirtied() *types.Address {
	return nil
}

func (ch selfdestructChange) revert(s *IntraBlockState) {
	obj := s.getStateObject(*ch.account)
	if obj != nil {
		obj.selfdestructed = ch.prev
		obj.setBalance(&ch.prevbalance)
	}
	// storageWipes no longer inferred here — see storageWipeAddChange.
}

func (ch selfdestructChange) dirtied() *types.Address {
	return ch.account
}

func (ch storageWipeAddChange) revert(s *IntraBlockState) {
	delete(s.storageWipes, *ch.account)
}

func (ch storageWipeAddChange) dirtied() *types.Address {
	// Does not by itself dirty the account (createObjectChange or
	// selfdestructChange, which triggered this wipe, handle dirtying).
	return nil
}

var ripemd = types.HexToAddress("0000000000000000000000000000000000000003")

func (ch touchChange) revert(s *IntraBlockState) {
}

func (ch touchChange) dirtied() *types.Address {
	return ch.account
}

func (ch balanceChange) revert(s *IntraBlockState) {
	if obj := s.getStateObject(*ch.account); obj != nil {
		obj.setBalance(&ch.prev)
	}
}

func (ch balanceChange) dirtied() *types.Address {
	return ch.account
}

func (ch balanceIncrease) revert(s *IntraBlockState) {
	if bi, ok := s.balanceInc[*ch.account]; ok {
		bi.increase = ch.prev
		bi.count--
		if bi.count == 0 {
			delete(s.balanceInc, *ch.account)
		}
	}
}

func (ch balanceIncrease) dirtied() *types.Address {
	return ch.account
}

func (ch balanceIncreaseTransfer) dirtied() *types.Address {
	return nil
}

func (ch balanceIncreaseTransfer) revert(s *IntraBlockState) {
	ch.bi.transferred = false
	// Undo the fold itself, not just the flag. setStateObject adds the
	// pending increase into the object's balance; for the createObject
	// path the object is removed by its own journal entry, but an object
	// materialized from the DB (getStateObject) is NOT journaled, so
	// without this it survives the revert carrying DB+increase and a
	// later same-block read (or write) sees/commits a phantom balance.
	//
	// Deliberately a direct map lookup, never getStateObject: if the
	// object-removal entry already reverted (LIFO order depends on the
	// caller), getStateObject would re-materialize the account from the
	// DB and subtract from a balance that never had the increase folded
	// in. A missing object means there is nothing to undo.
	//
	// The fold saturates at 2^256-1, so the undo restores the balance
	// captured before the fold rather than subtracting the increase. Any
	// object live here either is the one the fold wrote (later entries are
	// already reverted, LIFO) or was re-read from the DB while the flag was
	// still set, which also holds the pre-fold balance.
	if ch.account == nil {
		return
	}
	if obj, live := s.stateObjects[*ch.account]; live && obj != nil {
		obj.data.Balance = ch.prev
		// The live object owes the credit again: a FinalizeTx that leaves
		// credits pending must fold it first (settlePendingCredits).
		s.unsettledCredits = append(s.unsettledCredits, *ch.account)
	}
}
func (ch nonceChange) revert(s *IntraBlockState) {
	if obj := s.getStateObject(*ch.account); obj != nil {
		obj.setNonce(ch.prev)
	}
}

func (ch nonceChange) dirtied() *types.Address {
	return ch.account
}

func (ch codeChange) revert(s *IntraBlockState) {
	if obj := s.getStateObject(*ch.account); obj != nil {
		obj.setCode(ch.prevhash, ch.prevcode)
	}
}

func (ch codeChange) dirtied() *types.Address {
	return ch.account
}

func (ch storageChange) revert(s *IntraBlockState) {
	if obj := s.getStateObject(*ch.account); obj != nil {
		obj.setState(&ch.key, ch.prevalue)
	}
}

func (ch storageChange) dirtied() *types.Address {
	return ch.account
}

func (ch fakeStorageChange) revert(s *IntraBlockState) {
	if obj := s.getStateObject(*ch.account); obj != nil {
		obj.fakeStorage[ch.key] = ch.prevalue
	}
}

func (ch fakeStorageChange) dirtied() *types.Address {
	return ch.account
}

func (ch refundChange) revert(s *IntraBlockState) {
	s.refund = ch.prev
}

func (ch refundChange) dirtied() *types.Address {
	return nil
}

func (ch addLogChange) revert(s *IntraBlockState) {
	logs := s.logs[ch.txhash]
	if len(logs) == 1 {
		delete(s.logs, ch.txhash)
	} else {
		s.logs[ch.txhash] = logs[:len(logs)-1]
	}
	s.logSize--
}

func (ch addLogChange) dirtied() *types.Address {
	return nil
}

func (ch accessListAddAccountChange) revert(s *IntraBlockState) {
	/*
		One important invariant here, is that whenever a (addr, slot) is added, if the
		addr is not already present, the add causes two journal entries:
		- one for the address,
		- one for the (address,slot)
		Therefore, when unrolling the change, we can always blindly delete the
		(addr) at this point, since no storage adds can remain when come upon
		a single (addr) change.
	*/
	s.accessList.DeleteAddress(ch.address)
}

func (ch accessListAddAccountChange) dirtied() *types.Address {
	return nil
}

func (ch accessListAddSlotChange) revert(s *IntraBlockState) {
	s.accessList.DeleteSlot(ch.address, ch.slot)
}

func (ch accessListAddSlotChange) dirtied() *types.Address {
	return nil
}

func (ch transientStorageChange) revert(s *IntraBlockState) {
	s.transientStorage.Set(*ch.account, ch.key, ch.prevalue)
}

func (ch transientStorageChange) dirtied() *types.Address {
	return nil
}

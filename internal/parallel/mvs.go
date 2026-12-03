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

// Package parallel implements Block-STM optimistic parallel transaction execution.
//
// Block-STM executes all transactions in a block concurrently, each writing
// to a multi-version data store (MVS). After execution, transactions are
// validated in order: if tx[i] read a value that was later written by tx[j<i],
// tx[i] must re-execute. This repeats until all transactions are consistent.
package parallel

import (
	"sort"
	"sync"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/u256"
)

// LocationKey uniquely identifies a state location that can be read or written.
// It represents either an account-level property or a storage slot.
type LocationKey struct {
	Address types.Address
	Field   LocationField
	Slot    types.Hash // only used for FieldStorage
}

// LocationField identifies which part of an account is being accessed.
type LocationField uint8

const (
	FieldBalance     LocationField = 0
	FieldNonce       LocationField = 1
	FieldCode        LocationField = 2
	FieldCodeHash    LocationField = 3
	FieldStorage     LocationField = 4
	FieldSuicide     LocationField = 5
	FieldExist       LocationField = 6
	FieldCodeSize    LocationField = 7
	FieldIncarnation LocationField = 8
	// FieldStorageWipe is a per-address marker (no slot) recorded whenever an
	// address's whole storage is wiped — SELFDESTRUCT, CREATE-on-existing, or
	// fresh CREATE. It shadows storage reads of that address so a concurrent /
	// later tx never sees stale pre-wipe slot data. Mirrors the mvKeyTagWipe
	// poison-write in modules/state's MV adapter (the production parallel path).
	FieldStorageWipe LocationField = 9
)

// versionedValue is a single write to a location at a given transaction index.
type versionedValue struct {
	txIndex     int
	incarnation uint32 // incarnation of the writing tx
	value       []byte // serialized value; nil means "deleted"
	// delta, when non-nil, makes this version a balance increment over the
	// composition of the versions before it (value is then unused).
	delta *uint256.Int
}

// mvEntry holds all versions for one location, sorted by txIndex ascending.
type mvEntry struct {
	mu       sync.RWMutex
	versions []versionedValue
}

// MVS (Multi-Version Store) is the central data structure for Block-STM.
// It maintains a versioned view of all state locations, keyed by (address, field, slot).
// Each transaction writes to its own "version", and reads find the most recent
// write from a preceding transaction.
type MVS struct {
	shards [mvsShards]mvsShard
}

// mvsShards splits the location map so 32 workers do not serialise on one
// reader count: a single RWMutex's RLock/RUnlock is an atomic add on a
// shared cache line, and it was the executor's hottest instruction in
// round 35f's profile.
const mvsShards = 256

type mvsShard struct {
	mu      sync.RWMutex
	entries map[LocationKey]*mvEntry
}

// NewMVS creates a new empty multi-version store.
func NewMVS() *MVS {
	m := &MVS{}
	for i := range m.shards {
		m.shards[i].entries = make(map[LocationKey]*mvEntry)
	}
	return m
}

// shard picks the shard for a key from address, field and slot bytes.
func (m *MVS) shard(key LocationKey) *mvsShard {
	h := uint64(key.Address[0])<<8 | uint64(key.Address[19])
	h ^= uint64(key.Address[7])<<16 | uint64(key.Address[13])<<24
	h ^= uint64(key.Field) << 5
	h ^= uint64(key.Slot[0]) | uint64(key.Slot[31])<<8 | uint64(key.Slot[15])<<16
	h *= 0x9E3779B97F4A7C15
	return &m.shards[(h>>56)%mvsShards]
}

// getOrCreateEntry returns the mvEntry for a key, creating it if needed.
func (m *MVS) getOrCreateEntry(key LocationKey) *mvEntry {
	sh := m.shard(key)
	sh.mu.RLock()
	e, ok := sh.entries[key]
	sh.mu.RUnlock()
	if ok {
		return e
	}

	sh.mu.Lock()
	defer sh.mu.Unlock()
	// Double-check after acquiring write lock.
	if e, ok := sh.entries[key]; ok {
		return e
	}
	e = &mvEntry{}
	sh.entries[key] = e
	return e
}

// Write records that transaction txIndex (at given incarnation) wrote value to the given location.
// If txIndex already has a write here, it is overwritten (for re-execution).
func (m *MVS) Write(key LocationKey, txIndex int, incarnation uint32, value []byte) {
	e := m.getOrCreateEntry(key)
	e.mu.Lock()
	defer e.mu.Unlock()

	// Find or insert.
	idx := sort.Search(len(e.versions), func(i int) bool {
		return e.versions[i].txIndex >= txIndex
	})

	// Copy value to avoid external mutation.
	var vc []byte
	if value != nil {
		vc = make([]byte, len(value))
		copy(vc, value)
	}

	if idx < len(e.versions) && e.versions[idx].txIndex == txIndex {
		// Overwrite existing.
		e.versions[idx].value = vc
		e.versions[idx].incarnation = incarnation
		e.versions[idx].delta = nil
	} else {
		// Insert at sorted position.
		e.versions = append(e.versions, versionedValue{})
		copy(e.versions[idx+1:], e.versions[idx:])
		e.versions[idx] = versionedValue{txIndex: txIndex, incarnation: incarnation, value: vc}
	}
}

// WriteDelta records that transaction txIndex added delta to the account at
// key. It replaces any earlier write of txIndex at the key.
func (m *MVS) WriteDelta(key LocationKey, txIndex int, incarnation uint32, delta *uint256.Int) {
	e := m.getOrCreateEntry(key)
	e.mu.Lock()
	defer e.mu.Unlock()

	idx := sort.Search(len(e.versions), func(i int) bool {
		return e.versions[i].txIndex >= txIndex
	})
	d := delta.Clone()
	if idx < len(e.versions) && e.versions[idx].txIndex == txIndex {
		e.versions[idx].value = nil
		e.versions[idx].incarnation = incarnation
		e.versions[idx].delta = d
	} else {
		e.versions = append(e.versions, versionedValue{})
		copy(e.versions[idx+1:], e.versions[idx:])
		e.versions[idx] = versionedValue{txIndex: txIndex, incarnation: incarnation, delta: d}
	}
}

// ReadAccount returns the latest full write before txIndex (value, writer,
// incarnation, found) and the sum of the balance deltas written between
// that full write (or the start) and txIndex, nil when there are none.
func (m *MVS) ReadAccount(key LocationKey, txIndex int) (full []byte, fullTx int, fullInc uint32, found bool, delta *uint256.Int) {
	sh := m.shard(key)
	sh.mu.RLock()
	e, ok := sh.entries[key]
	sh.mu.RUnlock()
	if !ok {
		return nil, 0, 0, false, nil
	}

	e.mu.RLock()
	defer e.mu.RUnlock()

	idx := sort.Search(len(e.versions), func(i int) bool {
		return e.versions[i].txIndex >= txIndex
	})
	for i := idx - 1; i >= 0; i-- {
		v := e.versions[i]
		if v.delta != nil {
			if delta == nil {
				delta = new(uint256.Int)
			}
			u256.SatAdd(delta, delta, v.delta)
			continue
		}
		return v.value, v.txIndex, v.incarnation, true, delta
	}
	return nil, 0, 0, false, delta
}

// Read returns the value written by the latest transaction before txIndex.
// Account keys with deltas must use ReadAccount; here a delta version is
// reported as its composition over the full write before it.
// Returns (value, writerTxIndex, writerIncarnation, true) if found,
// or (nil, 0, 0, false) if no preceding transaction has written to this location.
func (m *MVS) Read(key LocationKey, txIndex int) ([]byte, int, uint32, bool) {
	sh := m.shard(key)
	sh.mu.RLock()
	e, ok := sh.entries[key]
	sh.mu.RUnlock()
	if !ok {
		return nil, 0, 0, false
	}

	e.mu.RLock()
	defer e.mu.RUnlock()

	// Find the latest version with txIndex < callerTxIndex.
	idx := sort.Search(len(e.versions), func(i int) bool {
		return e.versions[i].txIndex >= txIndex
	})

	if idx == 0 {
		return nil, 0, 0, false
	}

	v := e.versions[idx-1]
	if v.delta == nil {
		return v.value, v.txIndex, v.incarnation, true
	}
	var delta uint256.Int
	for i := idx - 1; i >= 0; i-- {
		w := e.versions[i]
		if w.delta != nil {
			u256.SatAdd(&delta, &delta, w.delta)
			continue
		}
		return composeAccount(w.value, &delta), w.txIndex, w.incarnation, true
	}
	return composeAccount(nil, &delta), -1, 0, true
}

// Delete removes all writes by txIndex from the store (used before re-execution).
func (m *MVS) Delete(key LocationKey, txIndex int) {
	sh := m.shard(key)
	sh.mu.RLock()
	e, ok := sh.entries[key]
	sh.mu.RUnlock()
	if !ok {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	idx := sort.Search(len(e.versions), func(i int) bool {
		return e.versions[i].txIndex >= txIndex
	})
	if idx < len(e.versions) && e.versions[idx].txIndex == txIndex {
		e.versions = append(e.versions[:idx], e.versions[idx+1:]...)
	}
}

// ApplyAll iterates over all MVS entries and calls fn with the final
// (highest txIndex < numTxs) value for each location. This is used after
// parallel execution to replay the validated state to the real StateWriter.
//
// An account with a full write gets the composition of that write and the
// deltas after it; an account with only deltas gets a nil value and their
// sum as delta.
func (m *MVS) ApplyAll(numTxs int, fn func(key LocationKey, value []byte, delta *uint256.Int) error) error {
	for i := range m.shards {
		sh := &m.shards[i]
		sh.mu.RLock()
		for key, e := range sh.entries {
			e.mu.RLock()
			// Find the latest version with txIndex < numTxs.
			idx := sort.Search(len(e.versions), func(i int) bool {
				return e.versions[i].txIndex >= numTxs
			})
			if idx > 0 {
				var delta *uint256.Int
				var val []byte
				fullFound := false
				for i := idx - 1; i >= 0; i-- {
					v := e.versions[i]
					if v.delta != nil {
						if delta == nil {
							delta = new(uint256.Int)
						}
						u256.SatAdd(delta, delta, v.delta)
						continue
					}
					// Copy value while holding the lock to avoid data race.
					if v.value != nil {
						val = make([]byte, len(v.value))
						copy(val, v.value)
					}
					fullFound = true
					break
				}
				e.mu.RUnlock()
				if fullFound {
					if err := fn(key, composeAccount(val, delta), nil); err != nil {
						sh.mu.RUnlock()
						return err
					}
				} else if err := fn(key, nil, delta); err != nil {
					sh.mu.RUnlock()
					return err
				}
			} else {
				e.mu.RUnlock()
			}
		}
		sh.mu.RUnlock()
	}
	return nil
}

// DeleteAll removes all writes by txIndex across all locations.
// We collect entries under RLock first, then release it before locking
// individual entries to prevent deadlock with getOrCreateEntry's Lock.
func (m *MVS) DeleteAll(txIndex int) {
	var snapshot []*mvEntry
	for i := range m.shards {
		sh := &m.shards[i]
		sh.mu.RLock()
		for _, e := range sh.entries {
			snapshot = append(snapshot, e)
		}
		sh.mu.RUnlock()
	}

	for _, e := range snapshot {
		e.mu.Lock()
		idx := sort.Search(len(e.versions), func(i int) bool {
			return e.versions[i].txIndex >= txIndex
		})
		if idx < len(e.versions) && e.versions[idx].txIndex == txIndex {
			e.versions = append(e.versions[:idx], e.versions[idx+1:]...)
		}
		e.mu.Unlock()
	}
}

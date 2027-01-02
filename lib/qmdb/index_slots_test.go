// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"encoding/binary"
	"math/rand"
	"testing"
)

// TestSlotTableAgainstMap runs the same puts, overwrites and deletes on the
// table and on a map of the same ten bytes.
func TestSlotTableAgainstMap(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	tab, want := newSlotTable(), map[keyPrefix]uint64{}
	keys := make([]Hash, 60000)
	for i := range keys {
		rng.Read(keys[i][:])
		if i%3 == 0 { // share nine bytes with the key before, differ in the tenth
			keys[i] = keys[max(i-1, 0)]
			keys[i][9]++
		}
	}
	for step := 0; step < 600000; step++ {
		k := &keys[rng.Intn(len(keys))]
		if growing := step/100000%2 == 0; rng.Intn(10) < 7 == growing {
			s := rng.Uint64() % slotMask
			tab.put(k, s)
			want[prefixOf(*k)] = s
		} else {
			tab.del(k)
			delete(want, prefixOf(*k))
		}
		if tab.n != len(want) {
			t.Fatalf("step %d: %d keys, want %d", step, tab.n, len(want))
		}
		if step%50000 == 49999 {
			for i := range keys {
				s, ok := tab.get(&keys[i])
				if w, in := want[prefixOf(keys[i])]; ok != in || s != w {
					t.Fatalf("step %d, key %d: %d,%v, want %d,%v", step, i, s, ok, w, in)
				}
			}
		}
	}
}

// TestSlotTableChosenKeys puts in keys that share their first bytes, as someone
// who grinds keys could. No search may get longer than random keys make it.
func TestSlotTableChosenKeys(t *testing.T) {
	const n = 200000
	for _, shared := range []int{0, 2, 4, 6} {
		tab := newSlotTable()
		for i := uint32(0); i < n; i++ {
			k := chosenKey(i, shared)
			tab.put(&k, uint64(i))
		}
		longest := 0
		for _, s := range tab.parts {
			run := 0
			for j := 0; j < 2*len(s); j++ { // twice round, for a run over the end
				if run++; s[j%len(s)].at == 0 {
					run = 0
				}
				longest = max(longest, run)
			}
		}
		places := 0
		for _, s := range tab.parts {
			places += len(s)
		}
		t.Logf("%d bytes shared: longest run %d, %.1f bytes an entry", shared, longest, 16*float64(places)/n)
		if tab.n != n || longest > 200 || places > 2*n {
			t.Errorf("%d bytes shared: %d keys in %d places, longest run %d", shared, tab.n, places, longest)
		}
	}
}

// chosenKey is the i-th key whose first bytes are all the same; the bytes after
// them count up, which is the closest together that keys can be.
func chosenKey(i uint32, shared int) (k Hash) {
	for j := range shared {
		k[j] = 0xA5
	}
	binary.BigEndian.PutUint32(k[shared:], i)
	return k
}

// TestTruncIndexAgainstWholeKeys runs the same operations on both indexes, over
// keys of which many share the whole prefix.
func TestTruncIndexAgainstWholeKeys(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	log := fakeSlots{}
	idx, want := NewTruncIndex(log.resolve), NewMapIndex()
	keys := make([]Hash, 3000)
	for i := range keys {
		rng.Read(keys[i][:])
		if i%4 != 0 {
			copy(keys[i][:10], keys[i-1][:10])
		}
	}
	for next := uint64(0); next < 200000; next++ {
		k := keys[rng.Intn(len(keys))]
		if rng.Intn(5) < 3 {
			log[next] = k
			idx.Put(k, next)
			want.Put(k, next)
		} else {
			idx.Delete(k)
			want.Delete(k)
		}
		k = keys[rng.Intn(len(keys))]
		s, ok := idx.Get(k)
		if w, in := want.Get(k); ok != in || s != w || idx.Len() != want.Len() {
			t.Fatalf("step %d: %d,%v of %d, want %d,%v of %d", next, s, ok, idx.Len(), w, in, want.Len())
		}
	}
	if c, u := IndexOverflowReasons(idx); c == 0 || u != 0 {
		t.Fatalf("%d collisions, %d unread", c, u)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"maps"
	"math/rand"
	"testing"
)

// rowCountStore counts the entry rows a load asks for.
type rowCountStore struct {
	mapStore
	entries int
}

func (s *rowCountStore) GetOne(table string, k []byte) ([]byte, error) {
	if table == EntryTable {
		s.entries++
	}
	return s.mapStore.GetOne(table, k)
}

func (m mapStore) clone() mapStore {
	c := newMapStore()
	for t, rows := range m {
		c[t] = map[string][]byte{}
		for k, v := range rows {
			c[t][k] = append([]byte(nil), v...)
		}
	}
	return c
}

// rebuilt loads every twig from its leaves, as a caller that asks for each
// scanned slot does.
func rebuilt(t *testing.T, s mapStore, src *Tree) *Tree {
	t.Helper()
	r := New()
	if err := r.LoadFrom(s); err != nil {
		t.Fatal(err)
	}
	r.SetIndex(NewMapIndex())
	last := int((src.NextSlot() - 1) / TwigSize)
	for id := range r.twigs {
		if err := r.loadTwigFrom(s, id, src.NextSlot(), 0, last, func(uint64, Hash, bool) {}, nil); err != nil {
			t.Fatal(err)
		}
	}
	r.rootDirty, r.upRebuild = true, true
	return r
}

func sameForest(t *testing.T, name string, got, want *Tree, keys int) {
	t.Helper()
	if got.Root() != want.Root() || got.NextSlot() != want.NextSlot() || got.LiveCount() != want.LiveCount() || got.LiveBits() != want.LiveBits() {
		t.Fatalf("%s: root %x next %d live %d/%d, want %x %d %d/%d", name, got.Root(), got.NextSlot(), got.LiveCount(), got.LiveBits(),
			want.Root(), want.NextSlot(), want.LiveCount(), want.LiveBits())
	}
	for i := range keys {
		a, aok := got.IndexLookup(uKey(i))
		b, bok := want.IndexLookup(uKey(i))
		if a != b || aok != bok {
			t.Fatalf("%s: key %d at %d %v, want %d %v", name, i, a, aok, b, bok)
		}
	}
	for id := range want.twigs {
		if got.twigs[id].leafRoot != want.twigs[id].leafRoot || got.twigs[id].bits != want.twigs[id].bits {
			t.Fatalf("%s: twig %d differs", name, id)
		}
	}
}

// A tree that adopts the stored roots of its sealed twigs is the tree that was
// flushed, and the one rebuilt from the leaves, and goes on like both: over
// random histories with dead, half dead and full twigs, any end of the last
// twig, and twigs flushed without a leaf blob.
func TestLoadAdoptsSealedTwigs(t *testing.T) {
	for seed := range int64(12) {
		rng := rand.New(rand.NewSource(seed))
		keys := 1500 + rng.Intn(4000)
		src, store := New(), newMapStore()
		if seed%3 != 0 { // else the first flush leaves twigs without a blob, like a genesis
			src.SetLeafStore(LeafStoreFromGetter(store))
		}
		var flushed uint64
		flush := func(tr *Tree, s mapStore) uint64 {
			next, _, err := tr.FlushTo(s, flushed)
			if err != nil {
				t.Fatal(err)
			}
			tr.CommitFlush()
			return next
		}
		change := func(trees []*Tree, n int) {
			for range n {
				i, v := rng.Intn(keys), rng.Int()
				if rng.Intn(3) == 0 {
					i /= 10
				}
				for _, tr := range trees {
					if v%11 == 0 {
						tr.Delete(uKey(i))
					} else {
						tr.Set(uKey(i), uVal(i, v))
					}
				}
			}
		}
		for i := range keys {
			src.Set(uKey(i), uVal(i, 0))
		}
		flushed = flush(src, store)
		src.SetLeafStore(LeafStoreFromGetter(store))
		for round := range 5 {
			change([]*Tree{src}, 800+rng.Intn(4000))
			if round%2 == 1 { // end on a full last twig
				for src.NextSlot()%TwigSize != 0 {
					src.Set(uKey(rng.Intn(keys)), uVal(1, rng.Int()))
				}
			}
			flushed = flush(src, store)
			got := New()
			if err := got.LoadFrom(store); err != nil {
				t.Fatalf("seed %d round %d: %v", seed, round, err)
			}
			slow := rebuilt(t, store, src)
			sameForest(t, "adopted against flushed", got, src, keys)
			sameForest(t, "adopted against rebuilt", got, slow, keys)
			if err := got.VerifyPersistedValues(store); err != nil {
				t.Fatalf("seed %d round %d: %v", seed, round, err)
			}
			// The same changes on top give the same tree and the same rows.
			a, b := store.clone(), store.clone()
			got.SetLeafStore(LeafStoreFromGetter(a))
			got.SetCold(ColdReaderFromGetter(a))
			slow.SetLeafStore(LeafStoreFromGetter(b))
			slow.SetCold(ColdReaderFromGetter(b))
			slow.entriesBase, slow.nextSlot = src.NextSlot(), src.NextSlot()
			change([]*Tree{got, slow}, 700)
			sameForest(t, "after more changes", got, slow, keys)
			flush(got, a)
			flush(slow, b)
			for tb := range b {
				if !maps.EqualFunc(a[tb], b[tb], func(x, y []byte) bool { return string(x) == string(y) }) {
					t.Fatalf("seed %d round %d: table %s differs after a flush", seed, round, tb)
				}
			}
		}
	}
}

// The load reads the rows of live entries only, and none of a dead slot.
func TestLoadReadsLiveEntriesOnly(t *testing.T) {
	src, store := New(), newMapStore()
	src.SetLeafStore(LeafStoreFromGetter(store))
	for v := range 6 {
		for i := range TwigSize {
			src.Set(uKey(i), uVal(i, v))
		}
	}
	src.Set(uKey(1), uVal(1, 9))
	if _, _, err := src.FlushTo(store, 0); err != nil {
		t.Fatal(err)
	}
	c := &rowCountStore{mapStore: store}
	if err := New().LoadFrom(c); err != nil {
		t.Fatal(err)
	}
	if c.entries != src.LiveCount() {
		t.Fatalf("%d entry rows read for %d live keys", c.entries, src.LiveCount())
	}
}

func damagedFixture(t *testing.T) (*Tree, mapStore) {
	t.Helper()
	src, store := New(), newMapStore()
	src.SetLeafStore(LeafStoreFromGetter(store))
	for i := range 3 * TwigSize {
		src.Set(uKey(i), uVal(i, 0))
	}
	for i := 0; i < TwigSize; i += 2 {
		src.Set(uKey(i), uVal(i, 1))
	}
	if _, _, err := src.FlushTo(store, 0); err != nil {
		t.Fatal(err)
	}
	src.CommitFlush()
	return src, store
}

// A damaged record of a sealed twig is refused at the load, whichever part of
// it is hit.
func TestLoadRefusesDamagedTwigRecord(t *testing.T) {
	_, store := damagedFixture(t)
	for at := range 64 + TwigSize/8 {
		store[TwigTable][string(be8(0))][at] ^= 4
		if err := New().LoadFrom(store); err == nil {
			t.Fatalf("byte %d of the record was damaged and the forest loaded", at)
		}
		store[TwigTable][string(be8(0))][at] ^= 4
	}
	if err := New().LoadFrom(store); err != nil {
		t.Fatal(err)
	}
}

// A damaged leaf blob doesn't touch the root: it stays the true one through
// more changes, and whatever needs the leaves refuses them.
func TestLoadWithDamagedBlobKeepsTheRoot(t *testing.T) {
	src, store := damagedFixture(t)
	blob := store[LeavesTable][string(be8(0))]
	blob[len(blob)-5] ^= 1
	got := New()
	if err := got.LoadFrom(store); err != nil {
		t.Fatal(err)
	}
	for i := range 500 {
		got.Set(uKey(i), uVal(i, 2))
		src.Set(uKey(i), uVal(i, 2))
	}
	if got.Root() != src.Root() {
		t.Fatal("a damaged blob changed the root")
	}
	if err := got.ensureHydrated(0); err == nil {
		t.Fatal("the damaged leaves were taken")
	}
	if err := got.VerifyPersistedValues(store); err == nil {
		t.Fatal("the check of the persisted values passed a damaged blob")
	}
	if got.Root() != src.Root() {
		t.Fatal("the refused leaves changed the root")
	}
}

// A damaged live entry doesn't stop the load, and the persisted check names its
// slot. A damaged value leaves the root true; a damaged key is not found when
// that key changes next, so the root goes wrong there: no such root is true.
func TestDamagedLiveEntryIsFoundByTheCheck(t *testing.T) {
	for _, at := range []int{0, 33} {
		src, store := damagedFixture(t)
		slot, _ := src.IndexLookup(uKey(1))
		store[EntryTable][string(be8(slot))][at] ^= 1
		got := New()
		if err := got.LoadFrom(store); err != nil || got.Root() != src.Root() {
			t.Fatalf("byte %d: root %x, err %v", at, got.Root(), err)
		}
		if err := got.VerifyPersistedValues(store); err == nil {
			t.Fatalf("byte %d: the check passed", at)
		}
		got.Set(uKey(1), uVal(1, 5))
		src.Set(uKey(1), uVal(1, 5))
		if same := got.Root() == src.Root(); same != (at >= 32) {
			t.Fatalf("byte %d: the root after a change is true: %v", at, same)
		}
	}
}

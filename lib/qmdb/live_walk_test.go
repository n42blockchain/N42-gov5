// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// noRangeIndex hides mapIndex's Range, as the MDBX-backed index has none.
type noRangeIndex struct{ m mapIndex }

func (n noRangeIndex) Get(k Hash) (uint64, bool) { return n.m.Get(k) }
func (n noRangeIndex) Put(k Hash, s uint64)      { n.m.Put(k, s) }
func (n noRangeIndex) Delete(k Hash)             { n.m.Delete(k) }
func (n noRangeIndex) Len() int                  { return n.m.Len() }

// walkTree fills two twigs and a bit, overwrites one key and deletes another.
func walkTree(t *testing.T, idx func(*Tree) Index) (*Tree, map[Hash][]byte) {
	t.Helper()
	tr := New()
	if idx != nil {
		tr.SetIndex(idx(tr))
	}
	want := map[Hash][]byte{}
	for i := uint64(0); i < 2*TwigSize+5; i++ {
		tr.Set(key(i), val(i))
		want[key(i)] = val(i)
	}
	tr.Set(key(3), []byte{0})
	want[key(3)] = []byte{0}
	tr.Delete(key(4))
	delete(want, key(4))
	tr.Root()
	return tr, want
}

func checkWalk(t *testing.T, tr *Tree, want map[Hash][]byte) {
	t.Helper()
	got := map[Hash][]byte{}
	next := uint64(0)
	if err := tr.WalkLive(func(slot uint64, k Hash, v []byte) error {
		if slot < next {
			t.Fatalf("slot %d after %d", slot, next)
		}
		next = slot + 1
		got[k] = bytes.Clone(v)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("visited %d keys, want %d", len(got), len(want))
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || !bytes.Equal(g, v) {
			t.Fatalf("key %x: got %x (%v), want %x", k, g, ok, v)
		}
	}
}

func TestWalkLiveEveryIndexType(t *testing.T) {
	for name, idx := range map[string]func(*Tree) Index{
		"flat (default)": nil,
		"map":            func(*Tree) Index { return newMapIndex() },
		"trunc":          func(tr *Tree) Index { return NewTruncIndex(tr.SlotKeyResolver(), 0) },
		"no range":       func(*Tree) Index { return noRangeIndex{newMapIndex()} },
	} {
		t.Run(name, func(t *testing.T) {
			tr, want := walkTree(t, idx)
			checkWalk(t, tr, want)

			// The same with the first twig's entries evicted to the store.
			store := newMapStore()
			tr.SetCold(ColdReaderFromGetter(store))
			tr.SetLeafStore(LeafStoreFromGetter(store))
			if _, _, err := tr.FlushTo(store, 0); err != nil {
				t.Fatal(err)
			}
			tr.CommitFlush()
			tr.EvictThrough(TwigSize)
			if tr.EntriesBase() == 0 {
				t.Fatal("nothing was evicted")
			}
			checkWalk(t, tr, want)
		})
	}
}

// An incomplete walk is an error, never a short count.
func TestWalkLiveRefusesIncompleteTree(t *testing.T) {
	nop := func(uint64, Hash, []byte) error { return nil }
	expect := func(t *testing.T, tr *Tree, want string) {
		t.Helper()
		if err := tr.WalkLive(nop); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want an error with %q", err, want)
		}
	}
	t.Run("unreadable cold entry", func(t *testing.T) {
		tr, want := walkTree(t, nil)
		store := newMapStore()
		tr.SetCold(ColdReaderFromGetter(store))
		if _, _, err := tr.FlushTo(store, 0); err != nil {
			t.Fatal(err)
		}
		tr.CommitFlush()
		tr.EvictThrough(TwigSize)
		checkWalk(t, tr, want)
		tr.SetCold(ColdReaderFromGetter(newMapStore())) // the rows are gone
		expect(t, tr, "has no entry")
	})
	t.Run("live hash-only slot", func(t *testing.T) {
		tr, _ := walkTree(t, nil)
		tr.entries[7] = entry{hashOnly: true}
		expect(t, tr, "no key and value")
	})
	t.Run("live key not indexed", func(t *testing.T) {
		tr, _ := walkTree(t, nil)
		tr.idx.Delete(key(9))
		expect(t, tr, "does not map live slot 9")
	})
	t.Run("live key indexed at another slot", func(t *testing.T) {
		tr, _ := walkTree(t, nil)
		tr.idx.Put(key(9), 10)
		expect(t, tr, "does not map live slot 9")
	})
	t.Run("live bit beyond the entry log", func(t *testing.T) {
		tr, _ := walkTree(t, nil)
		tr.nextSlot--
		expect(t, tr, "beyond the entry log")
	})
	t.Run("twig not loaded", func(t *testing.T) {
		tr, _ := walkTree(t, nil)
		tr.twigs[1] = nil
		expect(t, tr, "twig 1 is not loaded")
	})
	t.Run("indexed key not live", func(t *testing.T) {
		tr, _ := walkTree(t, nil)
		tr.idx.Put(key(1<<40), 4)
		expect(t, tr, "indexed keys")
	})
	t.Run("callback error", func(t *testing.T) {
		tr, _ := walkTree(t, nil)
		stop := errors.New("stop")
		n := 0
		if err := tr.WalkLive(func(uint64, Hash, []byte) error { n++; return stop }); !errors.Is(err, stop) || n != 1 {
			t.Fatalf("got %v after %d calls", err, n)
		}
	})
}

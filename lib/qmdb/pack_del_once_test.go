// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"reflect"
	"testing"
)

// TestPackDelOnceSamePackAgain: a pack that dies, gets new entries behind the
// dead ones and dies again is deleted each time, once, also when the first
// delete's write fails in between. The store is the one without the switch.
func TestPackDelOnceSamePackAgain(t *testing.T) {
	defer SetEntryPackForTest(true)()
	for _, lag := range []int{0, 2} {
		sides := []*captureSide{{}, {once: true}, {once: true, workers: 8}}
		for _, s := range sides {
			s.tr, s.store, s.lag = New(), newMapStore(), EvictLag{K: lag}
			s.wire()
		}
		last := func(s *captureSide) []byte { // the pack of slots 32..63
			v, _ := s.store.GetOne(EntryPackTable, be8(1))
			return v
		}
		step := func(name string, deletes [2]int, live, abort bool, change func(tr *Tree)) {
			t.Helper()
			for i, s := range sides {
				change(s.tr)
				buf, next, _, err := s.flush(0)
				if err == nil && abort {
					s.tr.AbortFlush()
					for _, tw := range s.tr.twigs {
						tw.metaDirty = true
					}
					buf, next, _, err = s.flush(0)
				}
				if err != nil {
					t.Fatal(err)
				}
				n := 0
				for _, r := range buf.rows {
					n += b2i(r.Del)
				}
				if want := deletes[min(i, 1)]; n != want {
					t.Fatalf("lag %d, %s, side %d: %d deletes, want %d", lag, name, i, n, want)
				}
				s.commit(t, buf, next)
				if (last(s) != nil) != live {
					t.Fatalf("lag %d, %s, side %d: pack on disk %v", lag, name, i, last(s) != nil)
				}
				if !reflect.DeepEqual(s.store, sides[0].store) {
					t.Fatalf("lag %d, %s, side %d: the stores differ", lag, name, i)
				}
			}
		}
		set := func(lo, hi uint64) func(tr *Tree) {
			return func(tr *Tree) {
				for k := lo; k < hi; k++ {
					tr.Set(key(k), val(k))
				}
			}
		}
		del := func(lo, hi uint64) func(tr *Tree) {
			return func(tr *Tree) {
				for k := lo; k < hi; k++ {
					tr.Delete(key(k))
				}
			}
		}
		step("fill", [2]int{0, 0}, true, false, set(0, 35))
		// The boundary pack's own check asks once more than its entries.
		step("die", [2]int{3, 1}, false, false, del(32, 35))
		step("again", [2]int{0, 0}, true, false, set(100, 104))
		step("die again, first write fails", [2]int{4, 1}, false, true, del(100, 104))
		step("a third time", [2]int{0, 0}, true, false, set(200, 202))
		step("replaced", [2]int{0, 0}, true, false, set(200, 202))
		for _, s := range sides {
			tr := New()
			tr.SetCold(ColdReaderFromGetter(s.store))
			tr.SetLeafStore(LeafStoreFromGetter(s.store))
			if err := tr.LoadFrom(s.store); err != nil || tr.Root() != sides[0].tr.Root() {
				t.Fatalf("lag %d: reload: %v", lag, err)
			}
		}
	}
}

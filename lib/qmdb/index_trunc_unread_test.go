package qmdb

import (
	"encoding/binary"
	"testing"
)

// An entry that is missing or damaged is an error for every user of the prefix
// index, never an absent key.
func TestTruncIndexUnreadableEntryIsAnError(t *testing.T) {
	for name, damage := range map[string]func(map[string][]byte, string){
		"missing": func(rows map[string][]byte, slot string) { delete(rows, slot) },
		"short":   func(rows map[string][]byte, slot string) { rows[slot] = []byte{1} },
		"damaged": func(rows map[string][]byte, slot string) { rows[slot][0] ^= 0xff },
	} {
		t.Run(name, func(t *testing.T) {
			tr, store := New(), newMapStore()
			tr.SetIndex(NewTruncIndex(tr.SlotKeyResolver(), 0))
			tr.SetCold(ColdReaderFromGetter(store))
			tr.Set(key(1), val(5))
			tr.Set(key(2), val(6))
			flushAndEvict(t, tr, store, 0)

			tr.ApplyOps([]Op{{KeyHash: key(1), Value: val(7)}, {KeyHash: key(3), Value: val(8)}})
			if err := tr.TakeIndexError(); err != nil {
				t.Fatalf("readable entries: %v", err)
			}
			damage(store[EntryTable], string(binary.BigEndian.AppendUint64(nil, 1)))

			if _, found, evicted := tr.GetVia(key(2), ColdReaderFromGetter(store)); found || !evicted {
				t.Fatalf("GetVia: found %v, evicted %v; want unreadable", found, evicted)
			}
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("GetProof took the key for absent")
					}
				}()
				tr.GetProof(key(2))
			}()
			before := tr.Root()
			for what, op := range map[string]Op{"set": {KeyHash: key(2), Value: val(9)}, "delete": {KeyHash: key(2)}} {
				_ = tr.TakeIndexError()
				tr.StartUndoRecording()
				tr.ApplyOps([]Op{op})
				if tr.TakeIndexError() == nil {
					t.Fatalf("%s went on without the entry", what)
				}
				if err := tr.ApplyUndo(tr.StopUndoRecording()); err != nil || tr.Root() != before {
					t.Fatalf("%s cannot be undone: %v", what, err)
				}
			}
			_ = tr.TakeIndexError()
			if err := tr.TakeIndexError(); err != nil {
				t.Fatal("the error is not cleared")
			}
		})
	}
}

// A key that shares its prefix with a live one is absent, also for GetVia.
func TestTruncIndexGetViaSharedPrefix(t *testing.T) {
	a, b := keyWithPrefix(7, 1), keyWithPrefix(7, 2)
	tr, store := New(), newMapStore()
	tr.SetIndex(NewTruncIndex(tr.SlotKeyResolver(), 0))
	tr.SetCold(ColdReaderFromGetter(store))
	tr.Set(a, val(5))
	check := func() {
		t.Helper()
		if _, found, _ := tr.GetVia(a, ColdReaderFromGetter(store)); !found {
			t.Fatal("live key not found")
		}
		if _, found, evicted := tr.GetVia(b, ColdReaderFromGetter(store)); found || evicted {
			t.Fatalf("absent key: found %v, evicted %v", found, evicted)
		}
	}
	check()
	flushAndEvict(t, tr, store, 0)
	check()
}

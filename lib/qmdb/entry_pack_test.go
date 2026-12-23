package qmdb

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
)

var rowsOfPacks int

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

type rowLog struct {
	rows []struct {
		table    string
		key, val []byte
		del      bool
	}
}

func (l *rowLog) add(table string, key, val []byte, del bool) error {
	l.rows = append(l.rows, struct {
		table    string
		key, val []byte
		del      bool
	}{table, key, val, del})
	return nil
}
func (l *rowLog) Put(table string, key, val []byte) error { return l.add(table, key, val, false) }
func (l *rowLog) Delete(table string, key []byte) error   { return l.add(table, key, nil, true) }

// packedTree is a tree over a store of either form.
type packedTree struct {
	t       *testing.T
	pack    bool
	store   mapStore
	tr      *Tree
	through uint64
	flushes int
}

func newPackedTree(t *testing.T, pack bool) *packedTree {
	p := &packedTree{t: t, pack: pack, store: newMapStore(), tr: New()}
	p.wire()
	return p
}

func (p *packedTree) wire() {
	p.tr.SetCold(ColdReaderFromGetter(p.store))
	p.tr.SetLeafStore(LeafStoreFromGetter(p.store))
}

func (p *packedTree) with(f func()) {
	defer SetEntryPackForTest(p.pack)()
	f()
}

func (p *packedTree) flush() {
	p.t.Helper()
	p.with(func() {
		var to Putter = p.store
		rows := &rowLog{}
		p.flushes++
		if p.flushes%2 == 0 { // as the live writer: captured, then replayed
			to = rows
		}
		sink, finish := FlushSink(to, false)
		next, _, err := p.tr.FlushTo(sink, p.through)
		if err == nil {
			err = finish()
		}
		if err == nil && len(rows.rows) != 0 {
			pd, fin := ReplaySink(p.store)
			for _, r := range rows.rows {
				if r.del {
					_ = pd.Delete(r.table, r.key)
				} else if err := pd.Put(r.table, r.key, r.val); err != nil {
					p.t.Fatal(err)
				}
				rowsOfPacks += b2i(r.table == EntryPackTable)
			}
			err = fin()
		}
		if err != nil {
			p.t.Fatal(err)
		}
		p.tr.CommitFlush()
		p.through = next
		p.tr.EvictThrough(next)
		p.tr.EvictTwigsThrough(next)
	})
}

func (p *packedTree) reload() {
	p.t.Helper()
	p.with(func() {
		p.tr = New()
		p.wire()
		if err := p.tr.LoadFrom(p.store); err != nil {
			p.t.Fatal(err)
		}
	})
}

// The packed log and the one-row log carry the same tree through random
// writes, deletes, undos and reloads, and hold the same entries at the end.
func TestEntryPackSameTree(t *testing.T) {
	for _, keepDead := range []bool{false, true} {
		plain, packed := newPackedTree(t, false), newPackedTree(t, true)
		both := []*packedTree{plain, packed}
		for _, p := range both {
			p.tr.SetRetainDeadEntryRows(keepDead)
		}
		rng := rand.New(rand.NewSource(7))
		for round := 0; round < 60; round++ {
			var undo [2]*BlockUndo
			n, seed := 1+rng.Intn(400), rng.Int63()
			for i, p := range both {
				p.with(func() {
					r := rand.New(rand.NewSource(seed))
					p.tr.StartUndoRecording()
					for j := 0; j < n; j++ {
						k := uint64(r.Intn(3000))
						if r.Intn(6) == 0 {
							p.tr.Delete(key(k))
						} else {
							p.tr.Set(key(k), bytes.Repeat([]byte{byte(j)}, 1+r.Intn(90)))
						}
					}
					undo[i] = p.tr.StopUndoRecording()
				})
				p.flush()
			}
			if rng.Intn(4) == 0 {
				for i, p := range both {
					p.with(func() {
						var pd PutDeleter = p.store
						if p.pack {
							pd = NewEntryPacker(p.store, true)
						}
						ft, err := p.tr.ApplyUndoWithStorage(pd, undo[i], p.through)
						if err != nil {
							t.Fatal(err)
						}
						p.through = ft
					})
					p.flush()
				}
			}
			if rng.Intn(5) == 0 {
				for _, p := range both {
					p.reload()
					p.tr.SetRetainDeadEntryRows(keepDead)
				}
			}
			if a, b := plain.tr.Root(), packed.tr.Root(); a != b {
				t.Fatalf("round %d: roots %x and %x", round, a, b)
			}
		}
		if len(packed.store[EntryTable]) != 0 || len(packed.store[EntryPackTable]) == 0 {
			t.Fatal("the packed store has one-row entries or no packs")
		}
		if rowsOfPacks == 0 {
			t.Fatal("no whole pack was made at the capture")
		}
		rows := 0
		for s := uint64(0); s < plain.tr.NextSlot()+EntryPackSlots; s++ {
			want, _ := plain.store.GetOne(EntryTable, be8(s))
			var got []byte
			packed.with(func() {
				var err error
				if got, err = EntryRow(packed.store, s); err != nil {
					t.Fatal(err)
				}
			})
			// A dead entry may stay in the pack of a live one, and only there.
			inLivePack := false
			for n := s / EntryPackSlots * EntryPackSlots; n < (s/EntryPackSlots+1)*EntryPackSlots; n++ {
				id := int(n / TwigSize)
				inLivePack = inLivePack || id < len(packed.tr.twigs) && packed.tr.twigs[id].bit(n%TwigSize)
			}
			if !bytes.Equal(got, want) && (keepDead || want != nil || !inLivePack) {
				t.Fatalf("slot %d: %x, want %x", s, got, want)
			}
			if want != nil {
				rows++
			}
		}
		if rows != len(plain.store[EntryTable]) || rows == 0 {
			t.Fatalf("%d rows compared, the store has %d", rows, len(plain.store[EntryTable]))
		}
		for i := uint64(0); i < 3000; i++ {
			var a, b []byte
			var oka, okb bool
			plain.with(func() { a, oka = plain.tr.Get(key(i)) })
			packed.with(func() { b, okb = packed.tr.Get(key(i)) })
			if oka != okb || !bytes.Equal(a, b) {
				t.Fatalf("key %d: %x %v and %x %v", i, a, oka, b, okb)
			}
		}
	}
}

func TestEntryPackRefusesTheOtherForm(t *testing.T) {
	for _, pack := range []bool{false, true} {
		p := newPackedTree(t, pack)
		p.with(func() { p.tr.Set(key(1), val(1)) })
		p.flush()
		restore := SetEntryPackForTest(!pack)
		err := New().LoadFrom(p.store)
		restore()
		if !errors.Is(err, ErrEntryForm) {
			t.Fatalf("store packed=%v read the other way: %v", pack, err)
		}
	}
}

func TestEntryPackDamagedRow(t *testing.T) {
	defer SetEntryPackForTest(true)()
	s := newMapStore()
	for _, row := range [][]byte{{1}, {1, 0, 0, 0}, {1, 0, 0, 0, 40, 1, 2}, {1, 0, 0, 0, 3, 1, 2, 3}} {
		_ = s.Put(EntryPackTable, be8(0), row)
		if v, err := EntryRow(s, 0); err == nil {
			t.Fatalf("row %x read as %x", row, v)
		}
	}
}

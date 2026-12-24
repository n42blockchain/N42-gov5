package qmdb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"sort"
)

// EnvEntryPack is N42_QMDB_ENTRY_PACK (perf branches only, default off).
//
// The entry log is one row per slot: a block that changes 313k accounts puts
// 313k rows and deletes as many dead ones, each a walk through the B-tree.
// Slots are consecutive, so with the switch on EntryPackSlots of them share
// one row of EntryPackTable. Nothing that is hashed changes: slots, leaves,
// twigs and roots are the same, only where an entry's bytes lie on disk.
//
// The form is fixed when the store is made and noted in MetaTable
// ("entryForm") by every flush. A tree refuses a store of the other form, and
// so do the tools that read EntryTable directly (RefusePackedEntries).
const EnvEntryPack = "N42_QMDB_ENTRY_PACK"

const (
	// EntryPackTable holds the packed entry log: BE8(slot/EntryPackSlots) ->
	// u32 LE mask of the slots present, then for each of them, ascending,
	// uvarint(length) and keyHash(32) || value.
	EntryPackTable = "qmdbEntryPacks"
	EntryPackSlots = 32

	entryFormKey  = "entryForm"
	entryFormPack = "pack32"
)

var entryPackOn = os.Getenv(EnvEntryPack) == "1"

// EntryPackOn reports whether N42_QMDB_ENTRY_PACK is on.
func EntryPackOn() bool { return entryPackOn }

// SetEntryPackForTest switches N42_QMDB_ENTRY_PACK and returns the restore.
func SetEntryPackForTest(on bool) func() {
	prev := entryPackOn
	entryPackOn = on
	return func() { entryPackOn = prev }
}

// ErrEntryForm: the store's entry log has the other form than this process
// reads.
var ErrEntryForm = errors.New("qmdb: entry log form differs from " + EnvEntryPack)

// checkEntryForm refuses a non-empty store written in the other form.
func checkEntryForm(g Getter) error {
	v, err := g.GetOne(MetaTable, []byte(entryFormKey))
	if err != nil {
		return err
	}
	switch {
	case len(v) == 0 && entryPackOn:
		return fmt.Errorf("%w: the store has one row per entry", ErrEntryForm)
	case len(v) != 0 && (!entryPackOn || string(v) != entryFormPack):
		return fmt.Errorf("%w: the store has form %q", ErrEntryForm, v)
	}
	return nil
}

// RefusePackedEntries is for code that walks EntryTable itself: it would see
// an empty log in a packed store, or miss the switch.
func RefusePackedEntries() error {
	if entryPackOn {
		return fmt.Errorf("%w: this path reads one row per entry", ErrEntryForm)
	}
	return nil
}

// EntryRow returns keyHash || value of slot, nil when it has no row.
func EntryRow(g Getter, slot uint64) ([]byte, error) {
	if !entryPackOn {
		return g.GetOne(EntryTable, be8(slot))
	}
	v, err := g.GetOne(EntryPackTable, be8(slot/EntryPackSlots))
	if err != nil || len(v) == 0 {
		return nil, err
	}
	at := uint(slot % EntryPackSlots)
	mask, rest, err := packMask(v)
	if err != nil {
		return nil, fmt.Errorf("slot %d: %w", slot, err)
	}
	if mask&(1<<at) == 0 {
		return nil, nil
	}
	var e []byte
	for n := bits.OnesCount32(mask & (1<<at - 1)); n >= 0; n-- {
		if e, rest, err = packNext(rest); err != nil {
			return nil, fmt.Errorf("slot %d: %w", slot, err)
		}
	}
	return e, nil
}

var errPackRow = errors.New("qmdb: damaged entry pack row")

func packMask(v []byte) (uint32, []byte, error) {
	if len(v) < 4 {
		return 0, nil, errPackRow
	}
	return binary.LittleEndian.Uint32(v), v[4:], nil
}

func packNext(v []byte) (entry, rest []byte, err error) {
	n, w := binary.Uvarint(v)
	if w <= 0 || n < 32 || n > uint64(len(v)-w) {
		return nil, nil, errPackRow
	}
	return v[w : w+int(n) : w+int(n)], v[w+int(n):], nil
}

// dropDeadPack deletes the pack of slot when none of its slots is live.
func (t *Tree) dropDeadPack(d Deleter, slot uint64) (bool, error) {
	if !t.packDead(slot) {
		return false, nil
	}
	if packDelOnce && !t.packsGone.add(slot) {
		return true, nil
	}
	return true, d.Delete(EntryPackTable, be8(slot/EntryPackSlots))
}

// packDead reports whether none of the slots of slot's pack is live.
func (t *Tree) packDead(slot uint64) bool {
	id := int(slot / TwigSize)
	if id >= len(t.twigs) || t.twigs[id] == nil {
		return false
	}
	at := slot % TwigSize / 8 / (EntryPackSlots / 8) * (EntryPackSlots / 8)
	return binary.LittleEndian.Uint32(t.twigs[id].bits[at:]) == 0
}

// EntryPackStore is what a packing sink writes to (kv.RwTx).
type EntryPackStore interface {
	Putter
	Getter
	Deleter
}

// EntryPacker turns the entry puts and deletes of one flush into pack rows
// and hands everything else through. Its keys may carry a shard prefix. The
// caller must call Finish before the store's transaction commits; until then
// the entries are not in the store, unless eager is set.
type EntryPacker struct {
	s     EntryPackStore
	rows  PutDeleter // set instead of s: a sink that cannot read
	eager bool
	packs map[string]*entryPack
	order []string
	last  *entryPack // the pack of the entry before, for consecutive slots
	lastK []byte
	ready [][]FlushRow // rows a parallel capture made already (flush_capture.go)
}

type entryPack struct {
	put, del uint32
	entry    [EntryPackSlots][]byte
}

// NewEntryPacker wraps s. An eager packer brings every entry to the store at
// once, for a caller that reads it back in between (undo).
func NewEntryPacker(s EntryPackStore, eager bool) *EntryPacker {
	return &EntryPacker{s: s, eager: eager, packs: map[string]*entryPack{}}
}

func (p *EntryPacker) at(key []byte) (*entryPack, uint, error) {
	if len(key) < 8 {
		return nil, 0, fmt.Errorf("qmdb: entry key of %d bytes", len(key))
	}
	pre := len(key) - 8
	slot := binary.BigEndian.Uint64(key[pre:])
	if p.last != nil && len(p.lastK) == len(key) && binary.BigEndian.Uint64(p.lastK[pre:]) == slot/EntryPackSlots && bytes.Equal(p.lastK[:pre], key[:pre]) {
		return p.last, uint(slot % EntryPackSlots), nil
	}
	k := make([]byte, len(key))
	copy(k, key[:pre])
	binary.BigEndian.PutUint64(k[pre:], slot/EntryPackSlots)
	e := p.packs[string(k)]
	if e == nil {
		e = &entryPack{}
		p.packs[string(k)] = e
		p.order = append(p.order, string(k))
	}
	p.last, p.lastK = e, k
	return e, uint(slot % EntryPackSlots), nil
}

// Put implements Putter. value must stay unchanged until Finish.
func (p *EntryPacker) Put(table string, key, value []byte) error {
	if table != EntryTable {
		if p.rows != nil {
			return p.rows.Put(table, key, value)
		}
		if table == MetaTable && len(key) >= 8 && string(key[len(key)-8:]) == "nextSlot" {
			form := append(append([]byte{}, key[:len(key)-8]...), entryFormKey...)
			if err := p.s.Put(MetaTable, form, []byte(entryFormPack)); err != nil {
				return err
			}
		}
		return p.s.Put(table, key, value)
	}
	if len(value) < 32 {
		return fmt.Errorf("qmdb: entry of %d bytes", len(value))
	}
	e, i, err := p.at(key)
	if err != nil {
		return err
	}
	e.put, e.del, e.entry[i] = e.put|1<<i, e.del&^(1<<i), value
	if p.eager {
		return p.Finish()
	}
	return nil
}

// Delete implements Deleter.
func (p *EntryPacker) Delete(table string, key []byte) error {
	if table != EntryTable {
		if p.rows != nil {
			return p.rows.Delete(table, key)
		}
		return p.s.Delete(table, key)
	}
	e, i, err := p.at(key)
	if err != nil {
		return err
	}
	e.put, e.del, e.entry[i] = e.put&^(1<<i), e.del|1<<i, nil
	if p.eager {
		return p.Finish()
	}
	return nil
}

// Finish writes the packs, in key order.
func (p *EntryPacker) Finish() error {
	if !sort.StringsAreSorted(p.order) {
		sort.Strings(p.order)
	}
	if p.rows != nil {
		return p.finishRows()
	}
	for _, k := range p.order {
		e := p.packs[k]
		if e.del == 1<<EntryPackSlots-1 { // the usual fate of a whole pack
			if err := p.s.Delete(EntryPackTable, []byte(k)); err != nil {
				return err
			}
			continue
		}
		mask := e.put
		if mask != 1<<EntryPackSlots-1 {
			// Entries of an earlier flush stay in the pack.
			old, err := p.s.GetOne(EntryPackTable, []byte(k))
			if err != nil {
				return err
			}
			if len(old) != 0 {
				had, rest, err := packMask(old)
				if err != nil {
					return err
				}
				for m := had; m != 0; m &= m - 1 {
					var o []byte
					if o, rest, err = packNext(rest); err != nil {
						return err
					}
					if bit := m & -m; (e.put|e.del)&bit == 0 {
						e.entry[bits.TrailingZeros32(bit)] = o
						mask |= bit
					}
				}
				if mask == had && e.put == 0 {
					continue // the deleted slots had no row
				}
			}
		}
		if mask == 0 {
			if err := p.s.Delete(EntryPackTable, []byte(k)); err != nil {
				return err
			}
			continue
		}
		if err := p.s.Put(EntryPackTable, []byte(k), e.encode(mask)); err != nil {
			return err
		}
	}
	p.reset()
	return nil
}

func (p *EntryPacker) reset() {
	p.packs, p.order, p.last = map[string]*entryPack{}, nil, nil
}

func (e *entryPack) encode(mask uint32) []byte {
	n := 4
	for m := mask; m != 0; m &= m - 1 {
		n += 2 + len(e.entry[bits.TrailingZeros32(m)])
	}
	row := binary.LittleEndian.AppendUint32(make([]byte, 0, n), mask)
	for m := mask; m != 0; m &= m - 1 {
		o := e.entry[bits.TrailingZeros32(m)]
		row = append(binary.AppendUvarint(row, uint64(len(o))), o...)
	}
	return row
}

// finishRows hands on whole packs as pack rows. The others need what the
// store holds, so their entries go on one by one, for the replay to pack.
func (p *EntryPacker) finishRows() error {
	if len(p.ready) != 0 {
		if len(p.order) != 0 {
			return errors.New("qmdb: an entry packer took more than one flush before Finish")
		}
		c := flushCapture{sink: p.rows.(BulkSink), workers: 1}
		err := c.add(p.ready)
		p.ready = nil
		return err
	}
	for _, k := range p.order {
		e := p.packs[k]
		if e.put == 1<<EntryPackSlots-1 {
			if err := p.rows.Put(EntryPackTable, []byte(k), e.encode(e.put)); err != nil {
				return err
			}
			continue
		}
		pre := len(k) - 8
		first := binary.BigEndian.Uint64([]byte(k[pre:])) * EntryPackSlots
		for i := uint64(0); i < EntryPackSlots; i++ {
			if (e.put|e.del)&(1<<i) == 0 {
				continue
			}
			key := binary.BigEndian.AppendUint64([]byte(k[:pre]), first+i)
			var err error
			if e.put&(1<<i) != 0 {
				err = p.rows.Put(EntryTable, key, e.entry[i])
			} else {
				err = p.rows.Delete(EntryTable, key)
			}
			if err != nil {
				return err
			}
		}
	}
	p.reset()
	return nil
}

// FlushSink returns the sink a flush should write to: p itself, or with
// N42_QMDB_ENTRY_PACK a packer over it. When p only collects rows for a later
// replay (it cannot read), whole packs are made here, off the writer, and the
// replay's own packer merges the rest. finish must run before p's transaction
// commits.
func FlushSink(p Putter, eager bool) (sink Putter, finish func() error) {
	if !entryPackOn {
		return p, func() error { return nil }
	}
	var pk *EntryPacker
	if s, ok := p.(EntryPackStore); ok {
		pk = NewEntryPacker(s, eager)
	} else if d, ok := p.(PutDeleter); ok {
		pk = &EntryPacker{rows: d, packs: map[string]*entryPack{}}
	} else {
		return p, func() error { return nil }
	}
	return pk, pk.Finish
}

// ReplaySink is where rows captured by FlushSink are replayed to: s itself,
// or a packer over it.
func ReplaySink(s EntryPackStore) (sink PutDeleter, finish func() error) {
	if !entryPackOn {
		return s, func() error { return nil }
	}
	pk := NewEntryPacker(s, false)
	return pk, pk.Finish
}

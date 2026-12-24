// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// One delete per dead pack. With N42_QMDB_ENTRY_PACK every entry that died
// since the last flush and whose pack holds no live entry any more asks for
// that pack's delete, so a pack that loses its last n entries at once is
// deleted n times, and the writer looks each of them up in the table.
//
// With the switch on a flush hands on the first of these deletes only. The
// store ends up the same: FlushTo issues all its pack deletes in one run, with
// no put in between, and there a repeat finds nothing. Packs are remembered
// for one flush only, since a later one may put the same pack again (slots
// appended behind dead ones) and delete it again. The staged slots stay
// complete, so an abort queues every slot as before.

package qmdb

import "os"

// packDelOnce is N42_QMDB_PACK_DEL_ONCE (default off).
var packDelOnce = os.Getenv("N42_QMDB_PACK_DEL_ONCE") == "1"

// PackDelOnceOn reports whether N42_QMDB_PACK_DEL_ONCE is on.
func PackDelOnceOn() bool { return packDelOnce }

// SetPackDelOnceForTest switches N42_QMDB_PACK_DEL_ONCE and returns the
// restore.
func SetPackDelOnceForTest(on bool) func() {
	prev := packDelOnce
	packDelOnce = on
	return func() { packDelOnce = prev }
}

// packMarks is a set of packs: a word of 64 packs for every twig.
type packMarks struct {
	words []uint64
	twigs []int // the words in use, for reset
}

// add reports whether slot's pack is new to the set.
func (m *packMarks) add(slot uint64) bool {
	id, bit := int(slot/TwigSize), uint64(1)<<(slot%TwigSize/EntryPackSlots)
	if id >= len(m.words) {
		m.words = append(m.words, make([]uint64, id+1-len(m.words))...)
	}
	if m.words[id]&bit != 0 {
		return false
	}
	if m.words[id] == 0 {
		m.twigs = append(m.twigs, id)
	}
	m.words[id] |= bit
	return true
}

func (m *packMarks) reset() {
	for _, id := range m.twigs {
		m.words[id] = 0
	}
	m.twigs = m.twigs[:0]
}

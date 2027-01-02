// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math/bits"
)

// slotTable maps the first ten bytes of a key hash to a slot, in 16 bytes a
// place and with no pointers for the garbage collector to follow. Each of its
// parts is an open-addressed array that grows on its own, so no growth copies
// the whole table.
//
// Key hashes can be ground by whoever chooses the keys. The part and the place
// therefore come from a hash with a random seed of this process, never from the
// key's bytes alone.
type slotTable struct {
	seed  [2]uint64
	n     int
	first int // places a part begins with, when a load knows its size
	used  [slotParts]uint32
	parts [slotParts][]slotPlace
}

const (
	slotPartBits = 12
	slotParts    = 1 << slotPartBits
	slotBits     = 48
	slotMask     = 1<<slotBits - 1
)

// slotPlace is free when at is 0. Otherwise at holds the key's bytes 8 and 9
// above the slot number plus one.
type slotPlace struct{ key, at uint64 }

func newSlotTable() *slotTable {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	return &slotTable{seed: [2]uint64{binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])}}
}

func (t *slotTable) hash(key, tag uint64) uint64 {
	hi, lo := bits.Mul64(key^t.seed[0], tag^t.seed[1])
	return hi ^ lo
}

// home is the place of a part of n places at which the search for h begins.
func home(h uint64, n int) int {
	hi, _ := bits.Mul64(h<<slotPartBits, uint64(n))
	return int(hi)
}

// find returns k's part and its place there, or the free place where the search
// ended (-1 in a part without places).
func (t *slotTable) find(k *Hash) (part, i int, found bool) {
	key, tag := binary.BigEndian.Uint64(k[:8]), uint64(binary.BigEndian.Uint16(k[8:10]))
	h := t.hash(key, tag)
	part = int(h >> (64 - slotPartBits))
	s := t.parts[part]
	if len(s) == 0 {
		return part, -1, false
	}
	for i = home(h, len(s)); s[i].at != 0; {
		if s[i].key == key && s[i].at>>slotBits == tag {
			return part, i, true
		}
		if i++; i == len(s) {
			i = 0
		}
	}
	return part, i, false
}

func (t *slotTable) get(k *Hash) (uint64, bool) {
	part, i, ok := t.find(k)
	if !ok {
		return 0, false
	}
	return t.parts[part][i].at&slotMask - 1, true
}

func (t *slotTable) put(k *Hash, slot uint64) {
	if slot >= slotMask {
		panic(fmt.Sprintf("qmdb: slot %d does not fit the index", slot))
	}
	part, i, found := t.find(k)
	if !found {
		// At most four places in five are taken: one is always free, which is
		// what ends a search.
		if n := int(t.used[part]) + 1; n*5 > len(t.parts[part])*4 {
			t.grow(part, max(n+n/2+4, t.first))
			_, i, _ = t.find(k)
		}
		t.used[part]++
		t.n++
	}
	t.parts[part][i] = slotPlace{binary.BigEndian.Uint64(k[:8]), uint64(binary.BigEndian.Uint16(k[8:10]))<<slotBits | (slot + 1)}
}

func (t *slotTable) grow(part, n int) {
	old, s := t.parts[part], make([]slotPlace, n)
	for _, p := range old {
		if p.at == 0 {
			continue
		}
		i := home(t.hash(p.key, p.at>>slotBits), n)
		for s[i].at != 0 {
			if i++; i == n {
				i = 0
			}
		}
		s[i] = p
	}
	t.parts[part] = s
}

func (t *slotTable) del(k *Hash) {
	part, free, found := t.find(k)
	if !found {
		return
	}
	// Move up every later entry whose search would otherwise end at the hole.
	s := t.parts[part]
	n := len(s)
	for i := free; ; {
		if i++; i == n {
			i = 0
		}
		if s[i].at == 0 {
			break
		}
		if (i-home(t.hash(s[i].key, s[i].at>>slotBits), n)+n)%n >= (i-free+n)%n {
			s[free], free = s[i], i
		}
	}
	s[free] = slotPlace{}
	t.used[part]--
	t.n--
}

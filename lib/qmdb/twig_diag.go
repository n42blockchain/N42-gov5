// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import "fmt"

// TwigDiag is a read-only account of one persisted twig: whether its meta row
// is self-consistent, and which leaf source (blob or entry log) reproduces the
// stored leaf root. It localizes a reload failure ("twig metadata
// inconsistent") to the meta row, the leaf blob or the entry log.
type TwigDiag struct {
	ID                    int
	MetaLen               int
	LiveBits              int
	MetaSelfConsistent    bool // hashNode(storedLeafRoot, hashBits(bits)) == storedRoot
	BlobPresent           bool
	BlobLeafRootMatches   bool // recomputed from the blob == storedLeafRoot
	BlobNonNull           int
	EntryRows             int
	EntryLeafRootMatches  bool // recomputed from entry rows == storedLeafRoot
	LiveWithoutRow        int  // live bit set, entry row missing
	BlobVsEntryDiffs      int  // slots where both have a leaf and they differ
	BlobOnly, EntryOnly   int  // leaf present in one source only
	FirstBlobVsEntryDiffs []int
}

func (d TwigDiag) String() string {
	return fmt.Sprintf("twig %d: metaLen=%d live=%d metaSelf=%v blob=%v blobNonNull=%d blobLeafRootOK=%v entryRows=%d entryLeafRootOK=%v liveNoRow=%d blobVsEntryDiffs=%d blobOnly=%d entryOnly=%d firstDiffs=%v",
		d.ID, d.MetaLen, d.LiveBits, d.MetaSelfConsistent, d.BlobPresent, d.BlobNonNull, d.BlobLeafRootMatches,
		d.EntryRows, d.EntryLeafRootMatches, d.LiveWithoutRow, d.BlobVsEntryDiffs, d.BlobOnly, d.EntryOnly, d.FirstBlobVsEntryDiffs)
}

// DiagnoseTwig reads twig id's meta row, leaf blob and entry rows from g and
// compares them. Slots at or above nextSlot are ignored.
func DiagnoseTwig(g Getter, id int, nextSlot uint64) (TwigDiag, error) {
	d := TwigDiag{ID: id}
	meta, err := g.GetOne(TwigTable, be8(uint64(id)))
	if err != nil {
		return d, err
	}
	d.MetaLen = len(meta)
	if len(meta) < 64+TwigSize/8 {
		return d, fmt.Errorf("twig %d: meta row length %d", id, len(meta))
	}
	var storedRoot, storedLeafRoot Hash
	var bits [TwigSize / 8]byte
	copy(storedRoot[:], meta[:32])
	copy(storedLeafRoot[:], meta[32:64])
	copy(bits[:], meta[64:64+TwigSize/8])
	for _, b := range bits {
		d.LiveBits += popcount8(b)
	}
	d.MetaSelfConsistent = hashNode(storedLeafRoot, hashBits(&bits)) == storedRoot

	blob := new([2 * TwigSize]Hash)
	d.BlobPresent = LeafStoreFromGetter(g).(LeafStoreInto).LeavesInto(id, blob)
	ent := new([2 * TwigSize]Hash)
	lo := uint64(id) * TwigSize
	for local := 0; local < TwigSize; local++ {
		slot := lo + uint64(local)
		if slot >= nextSlot {
			break
		}
		v, err := g.GetOne(EntryTable, be8(slot))
		if err != nil {
			return d, err
		}
		live := bits[local/8]&(1<<uint(local%8)) != 0
		if len(v) < 32 {
			if live {
				d.LiveWithoutRow++
			}
			continue
		}
		d.EntryRows++
		var kh Hash
		copy(kh[:], v[:32])
		ent[TwigSize+local] = hashLeaf(kh, v[32:])
	}
	for i := 0; i < TwigSize; i++ {
		b, e := blob[TwigSize+i], ent[TwigSize+i]
		if b != nullHash {
			d.BlobNonNull++
		}
		switch {
		case b != nullHash && e != nullHash && b != e:
			d.BlobVsEntryDiffs++
			if len(d.FirstBlobVsEntryDiffs) < 8 {
				d.FirstBlobVsEntryDiffs = append(d.FirstBlobVsEntryDiffs, i)
			}
		case b != nullHash && e == nullHash:
			d.BlobOnly++
		case b == nullHash && e != nullHash:
			d.EntryOnly++
		}
	}
	root := func(n *[2 * TwigSize]Hash) Hash {
		for base := TwigSize / 2; base >= 1; base /= 2 {
			hashNodesRun(n[:], base, base)
		}
		return n[1]
	}
	if d.BlobPresent {
		d.BlobLeafRootMatches = root(blob) == storedLeafRoot
	}
	d.EntryLeafRootMatches = root(ent) == storedLeafRoot
	return d, nil
}

// StalePrefix reports the largest k (0..TwigSize) such that the stored leaf
// root of twig id equals the leaf root of the persisted blob with leaves
// [k, TwigSize) nulled: a meta row written while the twig was only k slots
// full. -1 when no prefix matches or there is no blob.
func StalePrefix(g Getter, id int) (int, error) {
	meta, err := g.GetOne(TwigTable, be8(uint64(id)))
	if err != nil || len(meta) < 64 {
		return -1, err
	}
	var storedLeafRoot Hash
	copy(storedLeafRoot[:], meta[32:64])
	blob := new([2 * TwigSize]Hash)
	if !LeafStoreFromGetter(g).(LeafStoreInto).LeavesInto(id, blob) {
		return -1, nil
	}
	work := new([2 * TwigSize]Hash)
	for k := TwigSize; k >= 0; k-- {
		*work = *blob
		for i := k; i < TwigSize; i++ {
			work[TwigSize+i] = nullHash
		}
		for base := TwigSize / 2; base >= 1; base /= 2 {
			hashNodesRun(work[:], base, base)
		}
		if work[1] == storedLeafRoot {
			return k, nil
		}
	}
	return -1, nil
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"bytes"
	"testing"
)

// A tree whose last twig is full without a live slot is taken from a portable
// snapshot, reloads, takes one more slot in a new twig, gives it back by an
// undo and reloads again, each time with the same root and append position.
func TestFullDeadLastTwigImportAppendUndoReload(t *testing.T) {
	for _, twigs := range []int{1, 2, 3} {
		src := New()
		for i := range twigs * TwigSize {
			src.Set(uKey(i), uVal(i, 0))
		}
		for i := (twigs - 1) * TwigSize; i < twigs*TwigSize; i++ {
			src.Delete(uKey(i))
		}
		root, next := src.Root(), src.NextSlot()
		if !src.LastTwigDead() {
			t.Fatalf("%d twigs: the last one is not full and dead", twigs)
		}
		var buf bytes.Buffer
		md := PortableSnapshotMetadata{ChainID: 7, BlockNumber: 1, Root: root, NextSlot: next}
		if _, err := WritePortableSnapshotTombstone(&buf, md, src, nil); err != nil {
			t.Fatal(err)
		}
		tree, _, err := ImportPortableSnapshot(buf.Bytes(), 7, Hash{})
		if err != nil {
			t.Fatal(err)
		}
		store := newMapStore()
		tree.SetLeafStore(LeafStoreFromGetter(store))
		flushed, _, err := tree.FlushTo(store, 0)
		if err != nil {
			t.Fatal(err)
		}
		tree.CommitFlush()
		reload := func(when string) *Tree {
			t.Helper()
			r := New()
			if err := r.LoadFrom(store); err != nil {
				t.Fatalf("%d twigs, %s: %v", twigs, when, err)
			}
			if r.Root() != root || r.NextSlot() != next || !r.LastTwigDead() {
				t.Fatalf("%d twigs, %s: root %x next %d, want %x %d", twigs, when, r.Root(), r.NextSlot(), root, next)
			}
			r.SetLeafStore(LeafStoreFromGetter(store))
			return r
		}
		r := reload("after the import")
		// One more slot: the same root as the source tree gets.
		r.StartUndoRecording()
		r.Set(filledHash(0x77), []byte{1})
		undo := r.StopUndoRecording()
		src.Set(filledHash(0x77), []byte{1})
		if r.Root() != src.Root() || r.NextSlot() != next+1 {
			t.Fatalf("%d twigs: one more slot gives root %x next %d, want %x %d", twigs, r.Root(), r.NextSlot(), src.Root(), next+1)
		}
		if flushed, _, err = r.FlushTo(store, flushed); err != nil {
			t.Fatal(err)
		}
		r.CommitFlush()
		again := New()
		if err := again.LoadFrom(store); err != nil || again.Root() != src.Root() || again.NextSlot() != next+1 {
			t.Fatalf("%d twigs: reload with one more slot: root %x next %d err %v", twigs, again.Root(), again.NextSlot(), err)
		}
		if _, err := r.ApplyUndoWithStorage(store, undo, flushed); err != nil {
			t.Fatal(err)
		}
		if r.Root() != root || r.NextSlot() != next {
			t.Fatalf("%d twigs: undone to root %x next %d, want %x %d", twigs, r.Root(), r.NextSlot(), root, next)
		}
		reload("after the undo")
	}
}

// A full dead last twig whose stored roots do not agree is refused.
func TestFullDeadLastTwigWithDamagedMetaIsRefused(t *testing.T) {
	src := New()
	for i := range TwigSize {
		src.Set(uKey(i), uVal(i, 0))
	}
	for i := range TwigSize {
		src.Delete(uKey(i))
	}
	store := newMapStore()
	src.SetLeafStore(LeafStoreFromGetter(store))
	if _, _, err := src.FlushTo(store, 0); err != nil {
		t.Fatal(err)
	}
	for s := range uint64(TwigSize) {
		if err := store.Delete(EntryTable, be8(s)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Delete(LeavesTable, be8(0)); err != nil {
		t.Fatal(err)
	}
	if err := New().LoadFrom(store); err != nil {
		t.Fatalf("the honest meta: %v", err)
	}
	meta, _ := store.GetOne(TwigTable, be8(0))
	bad := bytes.Clone(meta)
	bad[40] ^= 1
	if err := store.Put(TwigTable, be8(0), bad); err != nil {
		t.Fatal(err)
	}
	if err := New().LoadFrom(store); err == nil {
		t.Fatal("a damaged leaf root was taken")
	}
}

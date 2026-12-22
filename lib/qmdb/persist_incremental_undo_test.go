// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"errors"
	"fmt"
	"math/rand"
	"testing"
)

// undoChain is a live chain that keeps every block's undo record.
type undoChain struct {
	*incChain
	undos []*BlockUndo
}

func (c *undoChain) block(t *testing.T, ops []rvOp) {
	t.Helper()
	c.tree.StartUndoRecording()
	rvApply(c.tree, ops)
	c.tree.Root()
	u := c.tree.StopUndoRecording()
	// Through the stored form, as a builder reads it.
	u, err := UnmarshalBlockUndo(u.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	c.undos = append(c.undos, u)
	if c.flushed, _, err = c.tree.FlushTo(c.store, c.flushed); err != nil {
		t.Fatal(err)
	}
	c.tree.CommitFlush()
	c.tree.EvictThrough(c.flushed)
	c.tree.EvictTwigsThrough(c.flushed)
}

// unwind reverts the newest block on the live tree and its store, and on the
// builder's tree if that had loaded it. It returns the builder's new cursor, 0
// if its tree could not be rewound and must be loaded in full.
func (c *undoChain) unwind(t *testing.T, miner *Tree, cursor uint64) uint64 {
	t.Helper()
	u := c.undos[len(c.undos)-1]
	c.undos = c.undos[:len(c.undos)-1]
	var err error
	if c.flushed, err = c.tree.ApplyUndoWithStorage(c.store, u, c.flushed); err != nil {
		t.Fatal(err)
	}
	if c.flushed, _, err = c.tree.FlushTo(c.store, c.flushed); err != nil {
		t.Fatal(err)
	}
	c.tree.CommitFlush()
	if cursor <= u.PrevNextSlot {
		return cursor
	}
	if err := miner.ApplyUndo(u); err != nil {
		return 0
	}
	return u.PrevNextSlot
}

// since returns the records from the first one at cursor on.
func (c *undoChain) since(cursor uint64) []*BlockUndo {
	i := len(c.undos)
	for i > 0 && c.undos[i-1].PrevNextSlot >= cursor {
		i--
	}
	return c.undos[i:]
}

// requireSameIndex compares every mapping with an independent full rebuild.
func requireSameIndex(t *testing.T, tag string, got *Tree, c *incChain) {
	t.Helper()
	ref := New()
	ref.SetIndex(NewMapIndex())
	ref.SetCold(ColdReaderFromGetter(c.store))
	ref.SetLeafStore(LeafStoreFromGetter(c.store))
	if err := ref.LoadFrom(c.store); err != nil {
		t.Fatalf("%s: %v", tag, err)
	}
	if got.LiveCount() != ref.LiveCount() || got.Root() != ref.Root() {
		t.Fatalf("%s: %d keys root %x, a full rebuild has %d keys root %x", tag, got.LiveCount(), got.Root(), ref.LiveCount(), ref.Root())
	}
	ref.idx.(IterableIndex).Range(func(k Hash, slot uint64) bool {
		if s, ok := got.idx.Get(k); !ok || s != slot {
			t.Fatalf("%s: key %x at slot %d (%v), a full rebuild has %d", tag, k[:6], s, ok, slot)
		}
		return true
	})
}

// TestIncrementalReloadFollowsDeletes: every shape of a delete between two
// loads, on a key in a sealed twig.
func TestIncrementalReloadFollowsDeletes(t *testing.T) {
	key := rvKey(1_000_003)
	set := func(n uint64) []rvOp { return []rvOp{{key: key, val: rvVal("w", n)}} }
	del := []rvOp{{key: key}}
	for name, blocks := range map[string][][]rvOp{
		"deleted":                                {del},
		"overwritten, deleted":                   {set(1), del},
		"deleted, written again":                 {del, set(1)},
		"deleted, written again, deleted":        {del, set(1), del},
		"deleted and written again in one block": {append(append([]rvOp{}, del...), set(1)...)},
		"deleted among other work":               {incWindowOps(100), del, incWindowOps(101)},
	} {
		t.Run(name, func(t *testing.T) {
			c := &undoChain{incChain: newIncChain(t, 10, 900)}
			miner, cursor, delta := c.newMiner(t)
			for _, ops := range blocks {
				c.block(t, ops)
			}
			if err := miner.LoadIncrementalWithUndos(c.store, cursor, delta, c.since(cursor)); err != nil {
				t.Fatal(err)
			}
			requireMatchesLive(t, name, miner, c.incChain)
			requireSameIndex(t, name, miner, c.incChain)
		})
	}
}

// TestIncrementalReloadBadUndoRecords: records with a gap, or records that name
// a wrong key, never make a load succeed with a wrong index.
func TestIncrementalReloadBadUndoRecords(t *testing.T) {
	c := &undoChain{incChain: newIncChain(t, 10, 900)}
	_, cursor, delta := c.newMiner(t)
	c.block(t, []rvOp{{key: rvKey(1_000_003)}, {key: rvKey(5_000_000), val: rvVal("n", 1)}})
	c.block(t, []rvOp{{key: rvKey(5_000_001), val: rvVal("n", 2)}})
	good := c.since(cursor)
	wrongKey := *good[0]
	wrongKey.Entries = []UndoEntry{{Slot: good[0].Entries[0].Slot, KeyHash: rvKey(1_000_004)}}
	liveSlot := *good[0]
	other, _, _ := c.newMiner(t)
	slot, _ := other.idx.Get(rvKey(1_000_004))
	liveSlot.Entries = append([]UndoEntry{{Slot: slot, KeyHash: rvKey(1_000_004)}}, good[0].Entries...)
	for name, undos := range map[string][]*BlockUndo{
		"none":           nil,
		"first missing":  good[1:],
		"last missing":   good[:1],
		"nil record":     {nil, good[1]},
		"wrong key":      {&wrongKey, good[1]},
		"live slot dies": {&liveSlot, good[1]},
	} {
		t.Run(name, func(t *testing.T) {
			fresh := New()
			fresh.SetCold(ColdReaderFromGetter(c.store))
			fresh.SetLeafStore(LeafStoreFromGetter(c.store))
			m := c.staleMiner(t, fresh, good)
			err := m.LoadIncrementalWithUndos(c.store, cursor, delta, undos)
			if err == nil {
				t.Fatal("accepted")
			}
			if errors.Is(err, ErrIncrementalUnavailable) {
				t.Fatalf("declined instead of refused: %v", err)
			}
		})
	}
	m := c.staleMiner(t, New(), good)
	if err := m.LoadIncrementalWithUndos(c.store, cursor, delta, good); err != nil {
		t.Fatalf("control: %v", err)
	}
	requireSameIndex(t, "control", m, c.incChain)
}

// staleMiner is a builder's tree as it was before the blocks of undos.
func (c *undoChain) staleMiner(t *testing.T, m *Tree, undos []*BlockUndo) *Tree {
	t.Helper()
	m.SetCold(ColdReaderFromGetter(c.store))
	m.SetLeafStore(LeafStoreFromGetter(c.store))
	if err := m.LoadFrom(c.store); err != nil {
		t.Fatal(err)
	}
	for i := len(undos) - 1; i >= 0; i-- {
		if err := m.ApplyUndo(undos[i]); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// TestIncrementalReloadRandomDeletes: random blocks that insert, overwrite,
// delete and re-create keys of a small set, with candidates peeled off the
// builder's tree, unwinds of one to three blocks and restarts of the builder.
// After every load the whole index equals an independent rebuild. No load is
// refused.
func TestIncrementalReloadRandomDeletes(t *testing.T) {
	rounds := 60
	if testing.Short() {
		rounds = 15
	}
	for seed := int64(1); seed <= 6; seed++ {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			c := &undoChain{incChain: newIncChain(t, 4, 900)}
			miner, cursor, delta := c.newMiner(t)
			ops := func() []rvOp {
				// Every block appends: its system calls write.
				out := []rvOp{{key: rvKey(uint64(8_000_000 + rng.Intn(1<<20))), val: rvVal("s", rng.Uint64())}}
				for range 1 + rng.Intn(120) {
					k := rvKey(1_000_000 + uint64(rng.Intn(400))) // sealed keys, used again and again
					switch rng.Intn(5) {
					case 0:
						out = append(out, rvOp{key: rvKey(uint64(9_000_000 + rng.Intn(1<<20))), val: rvVal("f", rng.Uint64())})
					case 1, 2:
						out = append(out, rvOp{key: k, val: rvVal("o", rng.Uint64())})
					default:
						out = append(out, rvOp{key: k})
					}
				}
				return out
			}
			deaths, fullLoads := 0, 0
			for r := range rounds {
				for range rng.Intn(6) {
					c.block(t, ops())
				}
				if rng.Intn(4) == 0 {
					for range min(1+rng.Intn(3), len(c.undos)) {
						if cursor = c.unwind(t, miner, cursor); cursor == 0 {
							miner, cursor, delta = c.newMiner(t)
							fullLoads++
						}
					}
					c.block(t, ops())
				}
				if rng.Intn(10) == 0 {
					miner, cursor, delta = c.newMiner(t)
				}
				undos := c.since(cursor)
				for _, u := range undos {
					deaths += len(u.Entries)
				}
				if err := miner.LoadIncrementalWithUndos(c.store, cursor, delta, undos); err != nil {
					t.Fatalf("round %d: %v", r, err)
				}
				cursor = miner.NextSlot()
				requireSameIndex(t, fmt.Sprint("round ", r), miner, c.incChain)
				// A candidate block on top, peeled again.
				miner.StartUndoRecording()
				rvApply(miner, ops())
				miner.Root()
				if err := miner.ApplyUndo(miner.StopUndoRecording()); err != nil {
					t.Fatal(err)
				}
			}
			if deaths == 0 {
				t.Fatal("no slot died in the whole run")
			}
			t.Logf("%d dead slots followed, %d full loads after an unwind the builder's tree could not follow", deaths, fullLoads)
		})
	}
}

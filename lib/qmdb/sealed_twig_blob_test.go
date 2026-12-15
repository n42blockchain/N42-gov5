package qmdb

import "testing"

// attachStore wires a tree to the store the way the node does each block
// (QMDBRootComputer.SetCold): cold entry reader plus leaf-blob store.
func attachStore(tr *Tree, s mapStore) {
	tr.SetCold(ColdReaderFromGetter(s))
	tr.SetLeafStore(LeafStoreFromGetter(s))
}

// runBlocks simulates per-block execution on a node: write a few keys, flush,
// commit, evict sealed twigs. kills lists genesis keys to overwrite, spread
// across the blocks so twig-0 slots die in several separately flushed blocks.
func runBlocks(t *testing.T, tr *Tree, s mapStore, kills []uint64, fresh uint64) {
	t.Helper()
	flushed := tr.NextSlot()
	for b, k := range kills {
		tr.Set(key(k), val(k+1_000_000))
		tr.Set(key(fresh+uint64(b)), val(fresh+uint64(b))) // a new key per block
		next, _, err := tr.FlushTo(s, flushed)
		if err != nil {
			t.Fatalf("block %d flush: %v", b, err)
		}
		tr.CommitFlush()
		flushed = next
		tr.EvictTwigsThrough(flushed)
	}
}

// reloadAndCheck restarts from the store and requires the same world root.
func reloadAndCheck(t *testing.T, s mapStore, want Hash) {
	t.Helper()
	re := New()
	attachStore(re, s)
	if err := re.LoadFrom(s); err != nil {
		t.Fatalf("restart reload: %v", err)
	}
	if got := re.Root(); got != want {
		t.Fatalf("restart root %x, want %x", got[:8], want[:8])
	}
}

// TestSealedTwigWithoutBlobKeepsFrozenLeaves is the restart regression of
// 2026-11-30 (repro A): a genesis alloc larger than one twig is flushed
// WITHOUT a leaf store, so sealed twig 0 has entry rows but no leaf blob. The
// node then loads it (sealed: node heap freed), blocks overwrite genesis keys
// (their twig-0 slots die) and each flush reclaimed the dead rows on the
// assumption that the leaf blob carries the frozen leaves. With no blob the
// frozen leaves were gone and every restart failed with
// errTwigMetaInconsistent.
func TestSealedTwigWithoutBlobKeepsFrozenLeaves(t *testing.T) {
	const genesis = 2762 // twig 0 full, twig 1 active
	s := newMapStore()
	g := New()
	for i := uint64(0); i < genesis; i++ {
		g.Set(key(i), val(i))
	}
	if _, _, err := g.FlushTo(s, 0); err != nil { // no leaf store, like the old genesis seed
		t.Fatal(err)
	}
	if len(s[LeavesTable]) != 0 {
		t.Fatalf("precondition: genesis flush wrote %d leaf blobs", len(s[LeavesTable]))
	}

	node := New()
	attachStore(node, s)
	if err := node.LoadFrom(s); err != nil {
		t.Fatal(err)
	}
	runBlocks(t, node, s, []uint64{3, 700, 1500, 2047, 2100}, 10_000)
	want := node.Root()
	reloadAndCheck(t, s, want)

	// A second session on the reloaded store must also survive a restart.
	node2 := New()
	attachStore(node2, s)
	if err := node2.LoadFrom(s); err != nil {
		t.Fatal(err)
	}
	runBlocks(t, node2, s, []uint64{5, 900, 2000}, 20_000)
	reloadAndCheck(t, s, node2.Root())
}

// TestBlockSealedTwigRestart (repro B): a small genesis, twig 0 filled by
// blocks with the leaf store wired, then genesis and block keys in the sealed
// twig 0 overwritten across several flushed blocks; a restart must reload the
// same root.
func TestBlockSealedTwigRestart(t *testing.T) {
	s := newMapStore()
	g := New()
	for i := uint64(0); i < 8; i++ {
		g.Set(key(i), val(i))
	}
	if _, _, err := g.FlushTo(s, 0); err != nil {
		t.Fatal(err)
	}
	node := New()
	attachStore(node, s)
	if err := node.LoadFrom(s); err != nil {
		t.Fatal(err)
	}
	// Fill past one twig in many small flushed blocks.
	flushed := node.NextSlot()
	for b := uint64(0); b < 60; b++ {
		for j := uint64(0); j < 40; j++ {
			k := 100 + b*40 + j
			node.Set(key(k), val(k))
		}
		next, _, err := node.FlushTo(s, flushed)
		if err != nil {
			t.Fatal(err)
		}
		node.CommitFlush()
		flushed = next
		node.EvictTwigsThrough(flushed)
	}
	if node.NextSlot() <= TwigSize {
		t.Fatalf("precondition: nextSlot %d does not seal twig 0", node.NextSlot())
	}
	runBlocks(t, node, s, []uint64{1, 7, 150, 900, 2000}, 50_000)
	reloadAndCheck(t, s, node.Root())
}

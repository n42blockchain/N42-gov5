package qmdb

import (
	"errors"
	"testing"
)

// failingGetter wraps a mapStore, counts every GetOne, and fails them all
// with err once err is set -- the shape of a getter over an MDBX tx that has
// already been rolled back ("nil transaction" on every read).
type failingGetter struct {
	s     mapStore
	reads int
	err   error
}

func (g *failingGetter) GetOne(table string, key []byte) ([]byte, error) {
	g.reads++
	if g.err != nil {
		return nil, g.err
	}
	return g.s.GetOne(table, key)
}

var errTxEnded = errors.New("mdbx: nil transaction")

// interleavedDeathsTree builds a tree whose twigs 0 and 1 are sealed, flushed
// with their leaf blobs and evicted, without ever having been hydrated (so the
// tree does not know their blobs exist), then overwrites keys alternately in
// twig 0 and twig 1 so deadFlushed interleaves the two twigs' slots. It returns
// the tree, the store, the flushed cursor and the dead slots.
func interleavedDeathsTree(t *testing.T) (*Tree, mapStore, uint64, []uint64) {
	t.Helper()
	s := newMapStore()
	tr := New()
	attachStore(tr, s)
	const n = 2*TwigSize + 100
	for i := uint64(0); i < n; i++ {
		tr.Set(key(i), val(i))
	}
	flushed, _, err := tr.FlushTo(s, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr.CommitFlush()
	tr.EvictThrough(flushed)
	tr.EvictTwigsThrough(flushed)
	// CommitFlush notes the blobs it made durable; forget that here, as for
	// twigs whose blob this tree never wrote or read (the case under test).
	for id := 0; id < 2; id++ {
		tr.twigs[id].blobOnDisk = false
	}
	for id := 0; id < 2; id++ {
		if tw := tr.twigs[id]; tw.nodes != nil || tw.blobOnDisk {
			t.Fatalf("precondition: twig %d resident=%v blobOnDisk=%v", id, tw.nodes != nil, tw.blobOnDisk)
		}
	}
	var dead []uint64
	for i := uint64(0); i < 50; i++ {
		for _, k := range []uint64{i * 7, TwigSize + i*7} { // twig 0, twig 1, twig 0, ...
			slot, ok := tr.idx.Get(key(k))
			if !ok {
				t.Fatalf("key %d not indexed", k)
			}
			tr.Set(key(k), val(k+1_000_000))
			dead = append(dead, slot)
		}
	}
	if len(tr.deadFlushed) != len(dead) {
		t.Fatalf("precondition: deadFlushed has %d slots, want %d", len(tr.deadFlushed), len(dead))
	}
	return tr, s, flushed, dead
}

// TestReclaimReaderErrorIsBoundedAndNotAbsent is the flush half of the mxcut2
// follower stall: FlushTo's dead-row reclaim ran with the leaf store and cold
// reader on a rolled-back tx. Every read failed, each failure was taken for
// "no blob", each twig was rebuilt from equally unreadable rows, the rebuild
// root mismatched, and because deadFlushed interleaved two twigs the
// back-to-back dedupe retried them once per dead slot. Now a read error stops
// the pass at the first read and surfaces as a LeafSourceError: no twig is held
// (no "no blob" claim), no row is deleted, the reclaim stays queued, and a
// flush through a live reader then reclaims every dead row.
func TestReclaimReaderErrorIsBoundedAndNotAbsent(t *testing.T) {
	tr, s, flushed, dead := interleavedDeathsTree(t)
	g := &failingGetter{s: s, err: errTxEnded}
	tr.SetCold(ColdReaderFromGetter(g))
	tr.SetLeafStore(LeafStoreFromGetter(g))

	_, _, err := tr.FlushTo(s, flushed)
	var lse *LeafSourceError
	if !errors.As(err, &lse) || !errors.Is(err, errTxEnded) {
		t.Fatalf("flush through a dead reader: err %v, want a LeafSourceError wrapping the read error", err)
	}
	if g.reads > 2 {
		t.Fatalf("flush through a dead reader made %d reads, want at most 2 (one per twig)", g.reads)
	}
	if len(tr.stagedDead) != 0 {
		t.Fatalf("%d dead rows staged for deletion through a dead reader", len(tr.stagedDead))
	}
	if len(tr.deadFlushed) != len(dead) {
		t.Fatalf("deadFlushed has %d slots after the failed flush, want all %d still queued", len(tr.deadFlushed), len(dead))
	}
	for _, slot := range dead {
		if v, _ := s.GetOne(EntryTable, be8(slot)); len(v) == 0 {
			t.Fatalf("dead slot %d row deleted by a flush whose reader failed", slot)
		}
	}
	for id := 0; id < 2; id++ {
		if tr.twigs[id].blobOnDisk {
			t.Fatalf("twig %d marked blobOnDisk from a failed read", id)
		}
	}

	// The tx rolled back; the caller aborts and retries on a live reader.
	tr.AbortFlush()
	live := &failingGetter{s: s}
	tr.SetCold(ColdReaderFromGetter(live))
	tr.SetLeafStore(LeafStoreFromGetter(live))
	if _, _, err := tr.FlushTo(s, flushed); err != nil {
		t.Fatalf("flush through a live reader: %v", err)
	}
	tr.CommitFlush()
	// Both twigs have blobs: one presence read each, however interleaved.
	if live.reads != 2 {
		t.Fatalf("live flush made %d reads, want 2 presence reads", live.reads)
	}
	for _, slot := range dead {
		if v, _ := s.GetOne(EntryTable, be8(slot)); len(v) != 0 {
			t.Fatalf("dead slot %d row not reclaimed by the live flush", slot)
		}
	}
	reloadAndCheck(t, s, tr.Root())
}

// TestReclaimUnrebuildableTwigTriedOncePerFlush: a sealed twig with no blob
// whose rows cannot reproduce its root is held -- but examined once per flush,
// not once per interleaved dead slot as the back-to-back dedupe allowed.
func TestReclaimUnrebuildableTwigTriedOncePerFlush(t *testing.T) {
	tr, s, flushed, dead := interleavedDeathsTree(t)
	// Lose both blobs and one still-live row per twig: neither twig can be
	// rebuilt from the log. (Corruption -- only the work bound is under test.)
	for id := uint64(0); id < 2; id++ {
		s.Delete(LeavesTable, be8(id))
		s.Delete(EntryTable, be8(id*TwigSize+1))
	}
	g := &failingGetter{s: s}
	tr.SetCold(ColdReaderFromGetter(g))
	tr.SetLeafStore(LeafStoreFromGetter(g))
	if _, _, err := tr.FlushTo(s, flushed); err != nil {
		t.Fatalf("flush: %v", err)
	}
	// Per twig: one presence read, one blob read, at most TwigSize row reads.
	if max := 2 * (2 + TwigSize); g.reads > max {
		t.Fatalf("flush made %d reads for 2 unrebuildable twigs, want at most %d", g.reads, max)
	}
	for _, slot := range dead {
		if v, _ := s.GetOne(EntryTable, be8(slot)); len(v) == 0 {
			t.Fatalf("dead slot %d of an unrebuildable twig was deleted", slot)
		}
	}
}

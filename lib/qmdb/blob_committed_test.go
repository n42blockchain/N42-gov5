package qmdb

import (
	"errors"
	"testing"
)

// deadGetter is a store reader whose transaction has ended: every read fails.
type deadGetter struct{}

func (deadGetter) GetOne(string, []byte) ([]byte, error) { return nil, errors.New("tx finished") }

// TestReclaimTrustsCommittedBlobs: on perf/g5-s2 the lag writer captures a
// block's QMDB rows while the tree's cold reader and leaf store still point
// at the import's finished read tx. A sealed twig whose blob this tree wrote
// and committed itself must have its dead rows reclaimed without reading
// the blob back; before the fix the presence check read through the dead
// tx, took the twig for blob-less, failed to rebuild it and kept every dead
// row (with a warning per twig per flush).
func TestReclaimTrustsCommittedBlobs(t *testing.T) {
	oneRowPerEntry(t)
	s := newMapStore()
	node := New()
	attachStore(node, s)
	flushed := uint64(0)
	// Fill two twigs and a bit in flushed blocks, every twig resident at
	// its flushes, so each sealed twig's blob is written by this tree.
	for b := uint64(0); b < 50; b++ {
		for j := uint64(0); j < 90; j++ {
			k := b*90 + j
			node.Set(key(k), val(k))
		}
		next, _, err := node.FlushTo(s, flushed)
		if err != nil {
			t.Fatal(err)
		}
		node.CommitFlush()
		flushed = next
		node.EvictThrough(flushed)
		node.EvictTwigsThrough(flushed)
	}
	if node.NextSlot() <= 2*TwigSize {
		t.Fatalf("precondition: nextSlot %d does not seal two twigs", node.NextSlot())
	}
	// The import's read tx is gone; the capture flushes through it.
	node.SetCold(ColdReaderFromGetter(deadGetter{}))
	node.SetLeafStore(LeafStoreFromGetter(deadGetter{}))
	kills := []uint64{3, 700, 2047, 2100, 4000}
	for b, k := range kills {
		node.Set(key(k), val(k+1_000_000))
		next, _, err := node.FlushTo(s, flushed)
		if err != nil {
			t.Fatalf("block %d flush: %v", b, err)
		}
		node.CommitFlush()
		flushed = next
	}
	// Slot of key k is k (every key was appended once, in order): the rows
	// of the killed slots must be gone.
	for _, k := range kills {
		if v, _ := EntryRow(s, k); v != nil {
			t.Errorf("dead row of slot %d kept: reclaim distrusted a blob this tree committed", k)
		}
	}
	reloadAndCheck(t, s, node.Root())
}

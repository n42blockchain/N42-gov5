package qmdb

import "testing"

// TestDiagnoseTwig checks the read-only twig diagnosis on a sealed twig
// flushed with a leaf store (consistent) and without one (blob missing).
func TestDiagnoseTwig(t *testing.T) {
	for _, withBlob := range []bool{true, false} {
		s := newMapStore()
		tr := New()
		if withBlob {
			attachStore(tr, s)
		}
		for i := uint64(0); i < TwigSize+100; i++ {
			tr.Set(key(i), val(i))
		}
		next, _, err := tr.FlushTo(s, 0)
		if err != nil {
			t.Fatal(err)
		}
		d, err := DiagnoseTwig(s, 0, next)
		if err != nil {
			t.Fatal(err)
		}
		if !d.MetaSelfConsistent || d.LiveBits != TwigSize || d.EntryRows != TwigSize || !d.EntryLeafRootMatches {
			t.Fatalf("withBlob=%v: %s", withBlob, d)
		}
		if d.BlobPresent != withBlob || d.BlobLeafRootMatches != withBlob {
			t.Fatalf("withBlob=%v: blob fields wrong: %s", withBlob, d)
		}
	}
}

package rawdb

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

func TestSnapshotBoundsFor(t *testing.T) {
	h := types.Hash{1}
	for _, c := range []struct{ pivot, from uint64 }{{1000, 745}, {100, 1}, {255, 1}, {256, 1}, {257, 2}, {1, 1}} {
		b := SnapshotBoundsFor(c.pivot, h)
		if b.Number != c.pivot+1 || b.StateFrom != c.pivot || b.HeadersFrom != c.from || b.NumberHash != h {
			t.Fatalf("pivot %d: %+v, want headersFrom %d", c.pivot, b, c.from)
		}
	}
}

func TestSnapshotPivotRoundTrip(t *testing.T) {
	_, tx := memdb.NewTestTx(t)
	if _, ok, err := ReadSnapshotBounds(tx); err != nil || ok {
		t.Fatalf("missing marker: ok=%v err=%v", ok, err)
	}
	h := types.Hash{9}
	if err := WriteSnapshotPivot(tx, 1000, h); err != nil {
		t.Fatal(err)
	}
	b, ok, err := ReadSnapshotBounds(tx)
	if err != nil || !ok || b != SnapshotBoundsFor(1000, h) || !b.IsSnapshot() {
		t.Fatalf("got %+v ok=%v err=%v", b, ok, err)
	}
}

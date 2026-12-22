package commitment

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
)

func qmdbTestKey(b byte) qmdb.Hash {
	var h qmdb.Hash
	h[0] = b
	h[31] = b
	return h
}

// newIndexPair builds a reload tree and a reference tree carrying the same
// keyHash -> slot mapping, which is the state verifyReloadIndex must accept.
func newIndexPair(t *testing.T, n int) (*QMDBRootComputer, *qmdb.Tree, qmdb.Index) {
	t.Helper()
	gotIdx, wantIdx := qmdb.NewMapIndex(), qmdb.NewMapIndex()
	for i := 0; i < n; i++ {
		k := qmdbTestKey(byte(i + 1))
		gotIdx.Put(k, uint64(i*10))
		wantIdx.Put(k, uint64(i*10))
	}
	r := &QMDBRootComputer{t: qmdb.New()}
	r.t.SetIndex(gotIdx)
	ref := qmdb.New()
	ref.SetIndex(wantIdx)
	return r, ref, gotIdx
}

func TestVerifyReloadIndexAcceptsIdenticalMappings(t *testing.T) {
	r, ref, _ := newIndexPair(t, 16)
	if !r.verifyReloadIndex(ref, "test") {
		t.Fatal("identical index mappings were reported as divergent")
	}
}

// TestVerifyReloadIndexCatchesStaleSlot is the P1 regression: a key mapped to the
// WRONG slot keeps the live-key count identical and can leave the world root
// byte-identical, so cardinality and root checks both pass. Only the mapping
// comparison sees it — and it has to, because Tree.Get resolves through the
// index without consulting the live bit.
func TestVerifyReloadIndexCatchesStaleSlot(t *testing.T) {
	r, ref, gotIdx := newIndexPair(t, 16)

	stale := qmdbTestKey(5)
	gotIdx.Put(stale, 99999) // points at a slot the rebuild says is not current

	if r.t.LiveCount() != ref.LiveCount() {
		t.Fatalf("precondition: cardinality must still match (%d vs %d)", r.t.LiveCount(), ref.LiveCount())
	}
	if r.verifyReloadIndex(ref, "test") {
		t.Fatal("a stale slot mapping passed verification; the check is still cardinality-only")
	}
}

// TestVerifyReloadIndexCatchesSubstitutedKey covers the equal-cardinality case
// where the reload dropped one key and grew another: the set argument behind the
// one-directional walk (equal counts + reference subset => equal sets) is what
// makes a single direction sufficient, so a substitution must be caught.
func TestVerifyReloadIndexCatchesSubstitutedKey(t *testing.T) {
	r, ref, gotIdx := newIndexPair(t, 16)

	gotIdx.Delete(qmdbTestKey(7))
	gotIdx.Put(qmdbTestKey(200), 70)

	if r.t.LiveCount() != ref.LiveCount() {
		t.Fatalf("precondition: cardinality must still match (%d vs %d)", r.t.LiveCount(), ref.LiveCount())
	}
	if r.verifyReloadIndex(ref, "test") {
		t.Fatal("a substituted key passed verification")
	}
}

// TestVerifyReloadIndexRefusesNonIterableIndex: a comparison that cannot run is
// not a pass.
func TestVerifyReloadIndexRefusesNonIterableIndex(t *testing.T) {
	r, _, _ := newIndexPair(t, 4)
	ref := qmdb.New()
	ref.SetIndex(opaqueIndex{})
	if r.verifyReloadIndex(ref, "test") {
		t.Fatal("a comparison that did not run was reported as passed")
	}
}

// opaqueIndex implements qmdb.Index without IterableIndex, standing in for the
// MDBX-backed index.
type opaqueIndex struct{}

func (opaqueIndex) Get(qmdb.Hash) (uint64, bool) { return 0, false }
func (opaqueIndex) Put(qmdb.Hash, uint64)        {}
func (opaqueIndex) Delete(qmdb.Hash)             {}
func (opaqueIndex) Len() int                     { return 0 }

// TestVerifyReloadComparesTheIndex runs the whole check against a store: it
// must pass a sound tree, and refuse a stale mapping that leaves the root, the
// live bits and the key count as they are.
func TestVerifyReloadComparesTheIndex(t *testing.T) {
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	db := memdb.NewTestDB(t)
	r := NewQMDBRootComputer()
	for i := byte(1); i <= 8; i++ {
		r.t.Set(qmdbTestKey(i), []byte{i, 1})
	}
	r.t.Set(qmdbTestKey(5), []byte{5, 2}) // slot 4 is dead now
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		_, err := r.FlushTo(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	r.CommitFlushed()

	if err := db.View(context.Background(), func(tx kv.Tx) error {
		if !r.verifyReload(tx, "test", 0) {
			t.Error("a sound tree was refused")
		}
		idx := qmdb.NewMapIndex()
		for i := byte(1); i <= 8; i++ {
			slot, _ := r.t.IndexLookup(qmdbTestKey(i))
			idx.Put(qmdbTestKey(i), slot)
		}
		idx.Put(qmdbTestKey(5), 4)
		r.t.SetIndex(idx)
		if r.verifyReload(tx, "test", 0) {
			t.Error("a stale mapping passed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

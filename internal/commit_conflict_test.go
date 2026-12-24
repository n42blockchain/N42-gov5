package internal

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/synclegacy"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

type conflictFixture struct {
	bc              *BlockChain
	p, a, b, a1, b1 *block.Block
}

func conflictBlock(number uint64, parent types.Hash, root byte) *block.Block {
	return block.NewBlock(&block.Header{
		Number:     uint256.NewInt(number),
		ParentHash: parent,
		Difficulty: uint256.NewInt(1),
		Root:       types.Hash{root},
	}, nil).(*block.Block)
}

// P(8) canonical; A(9) and B(9) siblings; A1(10) on A, B1(10) on B.
func newConflictFixture(t *testing.T) *conflictFixture {
	t.Helper()
	db := newRealignTestDB(t)
	f := &conflictFixture{}
	f.p = conflictBlock(8, types.Hash{}, 0x08)
	f.a = conflictBlock(9, f.p.Hash(), 0xa9)
	f.b = conflictBlock(9, f.p.Hash(), 0xb9)
	f.a1 = conflictBlock(10, f.a.Hash(), 0xaa)
	f.b1 = conflictBlock(10, f.b.Hash(), 0xba)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		for _, b := range []*block.Block{f.p, f.a, f.b, f.a1, f.b1} {
			if err := rawdb.WriteBlock(tx, b); err != nil {
				return err
			}
		}
		if err := rawdb.WriteCanonicalHash(tx, f.p.Hash(), 8); err != nil {
			return err
		}
		rawdb.WriteHeadBlockHash(tx, f.p.Hash())
		return rawdb.WriteHeadHeaderHash(tx, f.p.Hash())
	}); err != nil {
		t.Fatal(err)
	}
	f.bc = &BlockChain{ChainDB: db, ctx: context.Background()}
	f.bc.currentBlock.Store(f.p)
	return f
}

type canonView struct {
	rows   map[uint64]types.Hash
	marker types.Hash
	head   types.Hash
}

func (f *conflictFixture) view(t *testing.T) canonView {
	t.Helper()
	v := canonView{rows: map[uint64]types.Hash{}}
	if err := f.bc.ChainDB.View(context.Background(), func(tx kv.Tx) error {
		for n := uint64(8); n <= 11; n++ {
			h, err := rawdb.ReadCanonicalHash(tx, n)
			if err != nil {
				return err
			}
			v.rows[n] = h
		}
		v.marker = rawdb.ReadHotStuffCommittedHead(tx)
		v.head = rawdb.ReadHeadBlockHash(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return v
}

func requireSameCanon(t *testing.T, before, after canonView) {
	t.Helper()
	if before.marker != after.marker || before.head != after.head {
		t.Fatalf("committed marker/head moved: %x/%x -> %x/%x", before.marker, before.head, after.marker, after.head)
	}
	for n, h := range before.rows {
		if after.rows[n] != h {
			t.Fatalf("canonical row %d rewritten: %x -> %x", n, h, after.rows[n])
		}
	}
}

// Two verified commits at one height: the second is refused with the
// conflict evidence, and no canonical row, head or committed marker moves.
func TestConflictingCommitFailsClosed(t *testing.T) {
	f := newConflictFixture(t)
	if err := f.bc.CommitToCanonical(f.a.Hash()); err != nil {
		t.Fatal(err)
	}
	before := f.view(t)
	if before.marker != f.a.Hash() {
		t.Fatalf("marker = %x, want A", before.marker)
	}
	metricBefore := metricCommitConflict.Get()

	err := f.bc.CommitToCanonical(f.b.Hash())
	var ce *consensus.ConflictingCommitError
	if !errors.As(err, &ce) || !errors.Is(err, consensus.ErrConflictingCommit) {
		t.Fatalf("sibling commit err = %v, want a ConflictingCommitError", err)
	}
	if ce.Height != 9 || ce.Committed != f.a.Hash() || ce.Incoming != f.b.Hash() {
		t.Fatalf("evidence = %+v", ce)
	}
	requireSameCanon(t, before, f.view(t))
	if f.bc.CurrentBlock().Hash() != f.a.Hash() {
		t.Fatal("current block moved")
	}

	// A descendant of the losing sibling conflicts at the committed height.
	err = f.bc.CommitToCanonical(f.b1.Hash())
	if !errors.As(err, &ce) || ce.Height != 9 || ce.Incoming != f.b.Hash() || ce.TargetNumber != 10 {
		t.Fatalf("descendant commit err = %v, want a conflict at height 9", err)
	}
	requireSameCanon(t, before, f.view(t))
	if got := metricCommitConflict.Get() - metricBefore; got != 2 {
		t.Fatalf("conflict metric rose by %d, want 2", got)
	}

	// Late duplicates and ancestors on the committed chain stay harmless.
	if err := f.bc.CommitToCanonical(f.a.Hash()); err != nil {
		t.Fatalf("duplicate commit: %v", err)
	}
	if err := f.bc.CommitToCanonical(f.p.Hash()); err != nil {
		t.Fatalf("ancestor commit: %v", err)
	}
	requireSameCanon(t, before, f.view(t))

	// Extending the committed chain still works.
	if err := f.bc.CommitToCanonical(f.a1.Hash()); err != nil {
		t.Fatalf("extending commit: %v", err)
	}
	if v := f.view(t); v.marker != f.a1.Hash() || v.rows[10] != f.a1.Hash() || v.rows[9] != f.a.Hash() {
		t.Fatalf("extending commit did not advance: %+v", v)
	}
}

// The escape hatch restores the old rewrite (and its truncation).
func TestConflictingCommitLegacyRewrites(t *testing.T) {
	defer synclegacy.CommitRewrite.SetForTest(true)()
	f := newConflictFixture(t)
	if err := f.bc.CommitToCanonical(f.a1.Hash()); err != nil {
		t.Fatal(err)
	}
	if err := f.bc.CommitToCanonical(f.b.Hash()); err != nil {
		t.Fatalf("legacy sibling commit: %v", err)
	}
	v := f.view(t)
	if v.marker != f.b.Hash() || v.rows[9] != f.b.Hash() || v.rows[10] != (types.Hash{}) {
		t.Fatalf("legacy path did not rewrite and truncate: %+v", v)
	}
}

// A CommitQC names a block of another branch that this node refused, so its
// blocks were never stored. Their headers are kept: the branch is found to
// leave the committed chain, and the commit halts instead of waiting for ever.
func TestCommitOnARefusedBranchIsAConflict(t *testing.T) {
	f := newConflictFixture(t)
	f.bc.strayHeaders, _ = lru.New[types.Hash, strayHeader](maxStrayHeaders)
	if err := f.bc.CommitToCanonical(f.a.Hash()); err != nil {
		t.Fatal(err)
	}
	c9 := conflictBlock(9, f.p.Hash(), 0xc9)
	c10 := conflictBlock(10, c9.Hash(), 0xca)
	c11 := conflictBlock(11, c10.Hash(), 0xcb)
	lineage := func(b *block.Block) (bool, error) {
		t.Helper()
		on, err := f.bc.CommitLineage(b.Hash())
		var ce *consensus.ConflictingCommitError
		if err != nil && !errors.As(err, &ce) {
			t.Fatal(err)
		}
		return on, err
	}
	before := f.view(t)

	// Nothing known, then a gap in the ancestry: undecided.
	if on, err := lineage(c11); on || err != nil {
		t.Fatalf("unknown block: on chain %v, err %v", on, err)
	}
	f.bc.noteStrayHeaders(c11, c9)
	if on, err := lineage(c11); on || err != nil {
		t.Fatalf("block with a gap below it: on chain %v, err %v", on, err)
	}
	if err := f.bc.CommitToCanonical(c11.Hash()); err == nil || errors.Is(err, consensus.ErrConflictingCommit) {
		t.Fatalf("undecided commit err = %v, want a plain refusal", err)
	}

	f.bc.noteStrayHeaders(c10)
	_, err := lineage(c11)
	var ce *consensus.ConflictingCommitError
	if !errors.As(err, &ce) || ce.Height != 9 || ce.Committed != f.a.Hash() || ce.Incoming != c9.Hash() || ce.TargetNumber != 11 {
		t.Fatalf("lineage err = %v, want a conflict at height 9", err)
	}
	if err := f.bc.CommitToCanonical(c11.Hash()); !errors.Is(err, consensus.ErrConflictingCommit) {
		t.Fatalf("commit err = %v, want a conflict", err)
	}
	requireSameCanon(t, before, f.view(t))

	// The own chain: committed blocks are on it, an uncommitted child is not yet.
	for _, tc := range []struct {
		b  *block.Block
		on bool
	}{{f.p, true}, {f.a, true}, {f.a1, false}} {
		if on, err := lineage(tc.b); on != tc.on || err != nil {
			t.Fatalf("block %d: on chain %v, err %v, want %v", tc.b.Number64().Uint64(), on, err, tc.on)
		}
	}
}

// Both ways a refused or parentless block reaches this node keep its header.
func TestStrayHeadersAreKeptAndBounded(t *testing.T) {
	bc := &BlockChain{}
	bc.noteStrayHeaders(conflictBlock(1, types.Hash{}, 1)) // no cache: no-op
	bc.strayHeaders, _ = lru.New[types.Hash, strayHeader](2)
	bc.futureBlocks, _ = lru.New[types.Hash, *block.Block](4)
	b := conflictBlock(7, types.Hash{0x07}, 7)
	if err := bc.AddFutureBlock(b); err != nil {
		t.Fatal(err)
	}
	if h, ok := bc.strayHeaderOf(b.Hash()); !ok || h.parent != b.ParentHash() || h.number != 7 {
		t.Fatal("the header of a future block was not kept")
	}
	bc.noteStrayHeaders(conflictBlock(8, types.Hash{}, 8), conflictBlock(9, types.Hash{}, 9))
	if _, ok := bc.strayHeaderOf(b.Hash()); ok || bc.strayHeaders.Len() != 2 {
		t.Fatal("the kept headers are not bounded")
	}
}

// headerRun stores headers from the child of from up to height top, where the whole
// block is stored, and returns that block and the hashes by height.
func (f *conflictFixture) headerRun(t *testing.T, from *block.Block, top uint64, tag byte) (*block.Block, map[uint64]types.Hash) {
	t.Helper()
	n, parent := from.Number64().Uint64(), from.Hash()
	hashes := map[uint64]types.Hash{n: parent}
	var last *block.Block
	if err := f.bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error {
		for n++; n <= top; n++ {
			last = conflictBlock(n, parent, tag)
			rawdb.WriteHeader(tx, last.Header().(*block.Header))
			parent = last.Hash()
			hashes[n] = parent
		}
		return rawdb.WriteBlock(tx, last)
	}); err != nil {
		t.Fatal(err)
	}
	return last, hashes
}

func (f *conflictFixture) deleteHeader(t *testing.T, h types.Hash, n uint64) (restore func()) {
	t.Helper()
	var hdr *block.Header
	if err := f.bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error {
		hdr = rawdb.ReadHeader(tx, h, n)
		if err := tx.Delete(modules.Headers, modules.HeaderKey(n, h)); err != nil {
			return err
		}
		return tx.Delete(modules.HeaderNumber, h.Bytes())
	}); err != nil || hdr == nil {
		t.Fatal("no header to delete", err)
	}
	return func() {
		if err := f.bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error { rawdb.WriteHeader(tx, hdr); return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

// A commit far above the committed head is compared with it however many blocks lie
// between: it goes through on its chain and conflicts beside it. While a header on
// the way is missing it changes nothing, and it goes through once the header is here.
func TestCommitFarAboveTheCommittedHead(t *testing.T) {
	for _, top := range []uint64{40, 4105, 4106, 4110, 10_000} {
		f := newConflictFixture(t)
		if err := f.bc.CommitToCanonical(f.a.Hash()); err != nil {
			t.Fatal(err)
		}
		before := f.view(t)
		beside, _ := f.headerRun(t, f.b1, top, 0xb0)
		var ce *consensus.ConflictingCommitError
		if err := f.bc.CommitToCanonical(beside.Hash()); !errors.As(err, &ce) || ce.Height != 9 || ce.Incoming != f.b.Hash() {
			t.Fatalf("top %d: a commit beside the chain: %v", top, err)
		}
		if _, err := f.bc.CommitLineage(beside.Hash()); !errors.Is(err, consensus.ErrConflictingCommit) {
			t.Fatalf("top %d: its lineage: %v", top, err)
		}
		requireSameCanon(t, before, f.view(t))

		good, hashes := f.headerRun(t, f.a1, top, 0xa0)
		for _, n := range []uint64{11, 30, top - 1} {
			restore := f.deleteHeader(t, hashes[n], n)
			if err := f.bc.CommitToCanonical(good.Hash()); !errors.Is(err, consensus.ErrCommitLinkUnknown) || errors.Is(err, consensus.ErrConflictingCommit) {
				t.Fatalf("top %d without header %d: %v", top, n, err)
			} else if m := (*consensus.MissingLinkError)(nil); !errors.As(err, &m) || m.Number != n || m.Hash != hashes[n] {
				t.Fatalf("top %d without header %d: the error names %+v", top, n, m)
			}
			if on, err := f.bc.CommitLineage(good.Hash()); on || err != nil {
				t.Fatalf("top %d without header %d: lineage %v %v", top, n, on, err)
			}
			requireSameCanon(t, before, f.view(t))
			restore()
		}
		if err := f.bc.CommitToCanonical(good.Hash()); err != nil {
			t.Fatalf("top %d: %v", top, err)
		}
		if v := f.view(t); v.marker != good.Hash() || v.head != good.Hash() || v.rows[10] != f.a1.Hash() || v.rows[9] != f.a.Hash() {
			t.Fatalf("top %d: %+v", top, v)
		}
	}
}

// Without the header of the committed head nothing is compared, so nothing is
// committed but that head itself.
func TestCommitWithoutTheHeaderOfTheHead(t *testing.T) {
	f := newConflictFixture(t)
	if err := f.bc.CommitToCanonical(f.a.Hash()); err != nil {
		t.Fatal(err)
	}
	before := f.view(t)
	restore := f.deleteHeader(t, f.a.Hash(), 9)
	for _, b := range []*block.Block{f.b, f.b1, f.a1} {
		if err := f.bc.CommitToCanonical(b.Hash()); !errors.Is(err, consensus.ErrCommitLinkUnknown) {
			t.Fatalf("block %d: %v", b.Number64().Uint64(), err)
		}
	}
	requireSameCanon(t, before, f.view(t))
	restore()
	if err := f.bc.CommitToCanonical(f.a1.Hash()); err != nil {
		t.Fatal(err)
	}
}

// The first refusal of a conflicting commit is an ERROR line, the next ones about the
// same block are not.
func TestConflictIsAnErrorLineOnce(t *testing.T) {
	f := newConflictFixture(t)
	if err := f.bc.CommitToCanonical(f.a.Hash()); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{1, 0, 0} {
		lines := testlog.Lines(t, "CONFLICTING COMMIT REFUSED", func() {
			if err := f.bc.CommitToCanonical(f.b.Hash()); !errors.Is(err, consensus.ErrConflictingCommit) {
				t.Fatal(err)
			}
		})
		if len(lines) != want || want == 1 && !strings.Contains(strings.ToLower(lines[0]), "level=error") {
			t.Fatalf("attempt %d: %q", i+1, lines)
		}
	}
	if lines := testlog.Lines(t, "CONFLICTING COMMIT REFUSED", func() { _ = f.bc.CommitToCanonical(f.b1.Hash()) }); len(lines) != 1 {
		t.Fatalf("another block: %q", lines)
	}
}

// BenchmarkCommitLink is the time to compare a commit with a committed head 100,000
// blocks below it.
func BenchmarkCommitLink(b *testing.B) {
	const top = 100_000
	db := memdb.NewTestDB(b)
	start := conflictBlock(1, types.Hash{}, 1)
	last := start.Header().(*block.Header)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, last)
		for n := uint64(2); n <= top; n++ {
			last = conflictBlock(n, last.Hash(), 1).Header().(*block.Header)
			rawdb.WriteHeader(tx, last)
		}
		return rawdb.WriteHotStuffCommittedHead(tx, start.Hash())
	}); err != nil {
		b.Fatal(err)
	}
	bc := &BlockChain{ChainDB: db, ctx: context.Background()}
	b.ResetTimer()
	for range b.N {
		if _, err := bc.CommitLineage(last.Hash()); err != nil {
			b.Fatal(err)
		}
	}
}

// Below the committed head the headers decide which commit is on its chain, whatever the
// canonical row names. Without a header on the way a row can show that the commit is on
// the chain; one that names another block shows nothing, and the commit waits.
func TestLateCommitIsPlacedByTheHeaders(t *testing.T) {
	for _, missing := range []bool{false, true} {
		for _, row := range []string{"own", "none", "other", "unknown"} {
			f := newConflictFixture(t)
			if err := f.bc.CommitToCanonical(f.a1.Hash()); err != nil {
				t.Fatal(err)
			}
			if err := f.bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error {
				switch row {
				case "none":
					return tx.Delete(modules.HeaderCanonical, modules.EncodeBlockNumber(9))
				case "other":
					return rawdb.WriteCanonicalHash(tx, f.b.Hash(), 9)
				case "unknown":
					return rawdb.WriteCanonicalHash(tx, types.Hash{0xee}, 9)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if missing {
				if err := f.bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error {
					return tx.Delete(modules.Headers, modules.HeaderKey(10, f.a1.Hash()))
				}); err != nil {
					t.Fatal(err)
				}
			}
			before := f.view(t)
			for _, c := range []struct {
				name          string
				hash          types.Hash
				on, conflicts bool
			}{
				{"a", f.a.Hash(), !missing || row == "own", false},
				{"b", f.b.Hash(), missing && row == "other", !missing},
			} {
				on, err := f.bc.CommitLineage(c.hash)
				if on != c.on || errors.Is(err, consensus.ErrConflictingCommit) != c.conflicts {
					t.Errorf("missing %v, row %s: lineage of %s: %v %v", missing, row, c.name, on, err)
				}
				err = f.bc.CommitToCanonical(c.hash)
				if errors.Is(err, consensus.ErrConflictingCommit) != c.conflicts || errors.Is(err, consensus.ErrCommitLinkUnknown) != (missing && !c.on) {
					t.Errorf("missing %v, row %s: commit of %s: %v", missing, row, c.name, err)
				}
			}
			requireSameCanon(t, before, f.view(t))
		}
	}
}

// A stored header that is not the one of its hash is no link: it shows no conflict.
func TestConflictNeedsHeadersOfTheirHash(t *testing.T) {
	f := newConflictFixture(t)
	if err := f.bc.CommitToCanonical(f.a1.Hash()); err != nil {
		t.Fatal(err)
	}
	wrong := block.CopyHeader(f.a1.Header().(*block.Header))
	wrong.ParentHash = f.b.Hash()
	wrong.SetHash(f.a1.Hash())
	if err := f.bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error { rawdb.WriteHeader(tx, wrong); return nil }); err != nil {
		t.Fatal(err)
	}
	if on, err := f.bc.CommitLineage(f.a.Hash()); on || err != nil {
		t.Fatalf("lineage: %v %v", on, err)
	}
	if err := f.bc.CommitToCanonical(f.a.Hash()); !errors.Is(err, consensus.ErrCommitLinkUnknown) || errors.Is(err, consensus.ErrConflictingCommit) {
		t.Fatalf("commit: %v", err)
	}
}

// markerReadDB fails the reads of the committed-head marker while fails is set.
type markerReadDB struct {
	kv.RwDB
	fails bool
}

type markerReadTx struct {
	kv.RwTx
	db *markerReadDB
}

func (d *markerReadDB) Update(ctx context.Context, f func(tx kv.RwTx) error) error {
	return d.RwDB.Update(ctx, func(tx kv.RwTx) error { return f(markerReadTx{tx, d}) })
}

func (tx markerReadTx) GetOne(table string, key []byte) ([]byte, error) {
	if tx.db.fails && table == modules.HeadBlockKey && string(key) == "HotStuffCommittedHead" {
		return nil, errors.New("read failed")
	}
	return tx.RwTx.GetOne(table, key)
}

// A read of the marker that fails is not a missing marker: no commit is carried out, neither
// one beside the committed head nor one above it, and the error is an internal one. Without a
// marker, and when the read works again, commits go on.
func TestCommitWhileTheMarkerCannotBeRead(t *testing.T) {
	f := newConflictFixture(t)
	db := &markerReadDB{RwDB: f.bc.ChainDB}
	f.bc.ChainDB = db
	refused := func(when string, blocks ...*block.Block) {
		t.Helper()
		db.fails = true
		before := f.view(t)
		for _, b := range blocks {
			if err := f.bc.CommitToCanonical(b.Hash()); !consensus.IsInternalError(err) || errors.Is(err, consensus.ErrConflictingCommit) {
				t.Fatalf("%s, block %x: %v", when, b.Hash(), err)
			}
		}
		requireSameCanon(t, before, f.view(t))
		db.fails = false
	}
	refused("no marker yet", f.a)
	if err := f.bc.CommitToCanonical(f.a.Hash()); err != nil { // the first commit of a chain
		t.Fatal(err)
	}
	refused("with a marker", f.b, f.b1, f.a1)
	if err := f.bc.CommitToCanonical(f.b1.Hash()); !errors.Is(err, consensus.ErrConflictingCommit) {
		t.Fatalf("beside the committed head: %v", err)
	}
	if err := f.bc.CommitToCanonical(f.a1.Hash()); err != nil {
		t.Fatal(err)
	}
	if got := f.view(t).marker; got != f.a1.Hash() {
		t.Fatalf("marker %x", got)
	}
}

// A marker that names no block here stays the floor: no commit is carried out until the header
// of that block is here. One of zero bytes counts as none, and the next commit writes it.
func TestCommitWithADamagedMarker(t *testing.T) {
	for name, marker := range map[string][]byte{"an unknown block": bytes.Repeat([]byte{0xEE}, 32), "five bytes": {1, 2, 3, 4, 5}, "zero bytes": make([]byte, 32)} {
		t.Run(name, func(t *testing.T) {
			f := newConflictFixture(t)
			if err := f.bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error {
				return tx.Put(modules.HeadBlockKey, []byte("HotStuffCommittedHead"), marker)
			}); err != nil {
				t.Fatal(err)
			}
			before := f.view(t)
			err := f.bc.CommitToCanonical(f.a.Hash())
			if name == "zero bytes" {
				if err != nil || f.view(t).marker != f.a.Hash() {
					t.Fatalf("%v, marker %x", err, f.view(t).marker)
				}
				return
			}
			if !errors.Is(err, consensus.ErrCommitLinkUnknown) {
				t.Fatal(err)
			}
			requireSameCanon(t, before, f.view(t))
		})
	}
}

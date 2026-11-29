package txlookup

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

func tailBlock(num uint64, n int) []types.Hash {
	out := make([]types.Hash, n)
	for i := range out {
		out[i] = hashFor(num, i)
	}
	return out
}

func TestTailLookupAndDrop(t *testing.T) {
	tl := NewTail()
	for n := uint64(10); n < 20; n++ {
		tl.Add(n, tailBlock(n, 4))
	}
	if tl.Len() != 10 || tl.TxCount() != 40 {
		t.Fatalf("tail holds %d blocks / %d txs, want 10/40", tl.Len(), tl.TxCount())
	}
	if got, ok := tl.Lookup(hashFor(13, 2)); !ok || got != 13 {
		t.Fatalf("lookup = %d,%v want 13,true", got, ok)
	}

	tl.DropBelow(15)
	if _, ok := tl.Lookup(hashFor(13, 2)); ok {
		t.Fatal("a dropped block's transaction is still answerable")
	}
	if got, ok := tl.Lookup(hashFor(15, 0)); !ok || got != 15 {
		t.Fatalf("lookup after drop = %d,%v want 15,true", got, ok)
	}
	if first, ok := tl.FirstBlock(); !ok || first != 15 {
		t.Fatalf("firstBlock = %d,%v want 15,true", first, ok)
	}
	if tl.Len() != 5 || tl.TxCount() != 20 {
		t.Fatalf("after drop: %d blocks / %d txs, want 5/20", tl.Len(), tl.TxCount())
	}
}

// TestTailResetsOnGap: the tail's value is that it covers a contiguous range,
// so "not in the tail" can mean "older than the tail". A gap would break that
// and lookups would fall through to segments that do not have the block either.
func TestTailResetsOnGap(t *testing.T) {
	tl := NewTail()
	tl.Add(100, tailBlock(100, 3))
	tl.Add(101, tailBlock(101, 3))
	tl.Add(200, tailBlock(200, 3)) // gap

	if _, ok := tl.Lookup(hashFor(100, 0)); ok {
		t.Fatal("a pre-gap transaction is still answerable; the tail did not reset")
	}
	if first, ok := tl.FirstBlock(); !ok || first != 200 {
		t.Fatalf("firstBlock = %d,%v want 200,true", first, ok)
	}
}

func TestTailSealRange(t *testing.T) {
	tl := NewTail()
	for n := uint64(0); n < 10; n++ {
		tl.Add(n, tailBlock(n, 10)) // 10 txs each
	}
	// Needs 35 txs and must leave 4 blocks: blocks 0..3 give 40 >= 35.
	start, end, ok := tl.SealRange(35, 1000, 4)
	if !ok || start != 0 || end != 4 {
		t.Fatalf("sealRange = %d,%d,%v want 0,4,true", start, end, ok)
	}
	// Not enough sealable transactions once the keep-behind is honoured.
	if _, _, ok := tl.SealRange(1000, 1000, 4); ok {
		t.Fatal("sealRange offered a range that cannot reach minTx")
	}
	if _, _, ok := tl.SealRange(1, 1000, 10); ok {
		t.Fatal("sealRange offered a range that does not leave keepBlocks behind")
	}
}

// TestTailSealsIntoSegmentAndStaysAnswerable is the end-to-end property: a
// block sealed out of the tail is still findable, through the segment.
func TestTailSealsIntoSegmentAndStaysAnswerable(t *testing.T) {
	dir := t.TempDir()
	tl := NewTail()
	blockHashes := map[uint64][]types.Hash{}
	for n := uint64(500); n < 520; n++ {
		hs := tailBlock(n, 8)
		blockHashes[n] = hs
		tl.Add(n, hs)
	}

	start, end, ok := tl.SealRange(64, 1000, 4)
	if !ok {
		t.Fatal("nothing sealable")
	}
	if err := BuildSegmentFromSource(context.Background(), dir, start, end, tl.Source()); err != nil {
		t.Fatalf("seal: %v", err)
	}
	tl.DropBelow(end)

	svc, err := NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	svc.SetVerifier(func(blockNum uint64, txHash types.Hash) (uint64, bool) {
		for i, h := range blockHashes[blockNum] {
			if h == txHash {
				return uint64(i), true
			}
		}
		return 0, false
	})

	for n := uint64(500); n < 520; n++ {
		for i, h := range blockHashes[n] {
			if got, ok := tl.Lookup(h); ok {
				if got != n {
					t.Fatalf("tail: block %d tx %d = %d", n, i, got)
				}
				continue
			}
			got, err := svc.Lookup(nil, h)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil {
				t.Fatalf("block %d tx %d is in neither the tail nor a segment", n, i)
			}
			if *got != n {
				t.Fatalf("segment: block %d tx %d = %d", n, i, *got)
			}
		}
	}
}

// TestTailSealRangeBoundsByBlocks: a transaction threshold alone leaves the
// tail unbounded in blocks when blocks are small, and what a restart costs is
// set by blocks — it re-reads each unsealed one in full to recover its hashes.
func TestTailSealRangeBoundsByBlocks(t *testing.T) {
	tl := NewTail()
	for n := uint64(0); n < 300; n++ {
		tl.Add(n, tailBlock(n, 2)) // 600 txs in 300 blocks
	}
	// Nowhere near 1,000,000 transactions, but well past the block bound.
	start, end, ok := tl.SealRange(1_000_000, 100, 64)
	if !ok {
		t.Fatal("a tail 300 blocks deep offered nothing to seal")
	}
	if start != 0 || end != 100 {
		t.Fatalf("sealRange = %d,%d want 0,100", start, end)
	}
	// The block bound must still honour keepBlocks.
	if _, _, ok := tl.SealRange(1_000_000, 100, 300); ok {
		t.Fatal("the block bound overrode keepBlocks")
	}
}

// TestTailSealRangeKeepTx: large blocks keep fewer blocks behind the seal point
// (bounded by transactions), at least one block always stays, and keepTx <= 0
// is exactly SealRange.
func TestTailSealRangeKeepTx(t *testing.T) {
	tl := NewTail()
	for n := uint64(0); n < 20; n++ {
		tl.Add(n, tailBlock(n, 100)) // 100 txs each
	}
	// keepBlocks 10 alone leaves blocks 0..9 sealable; minTx 250 takes 0..2.
	if s, e, ok := tl.SealRangeKeepTx(250, 1000, 10, 0); !ok || s != 0 || e != 3 {
		t.Fatalf("keepTx 0 = %d,%d,%v want 0,3,true", s, e, ok)
	}
	if s, e, ok := tl.SealRange(250, 1000, 10); !ok || s != 0 || e != 3 {
		t.Fatalf("SealRange = %d,%d,%v want 0,3,true", s, e, ok)
	}
	// keepTx 300 keeps only the newest 3 blocks: 17 sealable, maxBlocks 100
	// and minTx 1700 take all 17.
	if s, e, ok := tl.SealRangeKeepTx(1700, 100, 10, 300); !ok || s != 0 || e != 17 {
		t.Fatalf("keepTx 300 = %d,%d,%v want 0,17,true", s, e, ok)
	}
	// Without the tx bound the same request cannot reach 1700 sealable txs.
	if _, _, ok := tl.SealRangeKeepTx(1700, 100, 10, 0); ok {
		t.Fatal("keepBlocks alone offered 1700 txs out of 10 sealable blocks")
	}
	// A keepTx smaller than one block still keeps the newest block.
	if s, e, ok := tl.SealRangeKeepTx(1_000_000, 19, 10, 1); !ok || s != 0 || e != 19 {
		t.Fatalf("keepTx 1 = %d,%d,%v want 0,19,true", s, e, ok)
	}
	if _, _, ok := tl.SealRangeKeepTx(1_000_000, 20, 10, 1); ok {
		t.Fatal("keepTx 1 sealed the newest block")
	}
}

// TestTailReAddReplacesWithoutReset: re-adding a held height (a repeated
// commit, or a re-org from that height) replaces it and everything above it,
// and keeps the older unsealed blocks; a height below the tail is ignored.
func TestTailReAddReplacesWithoutReset(t *testing.T) {
	tl := NewTail()
	for n := uint64(10); n < 15; n++ {
		tl.Add(n, tailBlock(n, 3))
	}
	// Repeated add of the newest block: idempotent.
	tl.Add(14, tailBlock(14, 3))
	if tl.Len() != 5 || tl.TxCount() != 15 {
		t.Fatalf("repeated add: len %d txs %d, want 5/15", tl.Len(), tl.TxCount())
	}
	// Re-org at 12: a different block replaces 12, and 13-14 leave.
	other := []types.Hash{{0xee, 1}, {0xee, 2}}
	tl.Add(12, other)
	if tl.Len() != 3 || tl.TxCount() != 8 {
		t.Fatalf("re-org add: len %d txs %d, want 3/8", tl.Len(), tl.TxCount())
	}
	for _, h := range tailBlock(12, 3) {
		if _, ok := tl.Lookup(h); ok {
			t.Fatalf("displaced block 12 transaction %x still resolves", h)
		}
	}
	for _, h := range tailBlock(13, 3) {
		if _, ok := tl.Lookup(h); ok {
			t.Fatalf("dropped block 13 transaction %x still resolves", h)
		}
	}
	if n, ok := tl.Lookup(other[1]); !ok || n != 12 {
		t.Fatalf("replacement transaction: %d %v", n, ok)
	}
	if n, ok := tl.Lookup(hashFor(10, 0)); !ok || n != 10 {
		t.Fatalf("older block 10 lost: %d %v", n, ok)
	}
	// Below the tail: ignored, nothing dropped.
	tl.Add(5, tailBlock(5, 3))
	if first, _ := tl.FirstBlock(); first != 10 || tl.Len() != 3 {
		t.Fatalf("below-tail add changed the tail: first %d len %d", first, tl.Len())
	}
	tl.Add(13, tailBlock(13, 1))
	if tl.Len() != 4 {
		t.Fatalf("successor after re-org: len %d, want 4", tl.Len())
	}
}

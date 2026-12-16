package internal

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// alignFixture: P(8) <- A(9) <- A1(10), canonical 8..10 with head A1, the
// QMDB applied head at A(9) and the committed-head marker at marker. No
// consensus restart record exists (the amnesia case).
func alignFixture(t *testing.T, marker func(p, a, a1 *block.Block) types.Hash) (*BlockChain, *block.Block, *block.Block, *block.Block) {
	t.Helper()
	db := newRealignTestDB(t)
	p := conflictBlock(8, types.Hash{}, 0x08)
	a := conflictBlock(9, p.Hash(), 0xa9)
	a1 := conflictBlock(10, a.Hash(), 0xaa)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		for _, b := range []*block.Block{p, a, a1} {
			if err := rawdb.WriteBlock(tx, b); err != nil {
				return err
			}
			if err := rawdb.WriteCanonicalHash(tx, b.Hash(), b.Number64().Uint64()); err != nil {
				return err
			}
		}
		rawdb.WriteHeadBlockHash(tx, a1.Hash())
		if err := rawdb.WriteHeadHeaderHash(tx, a1.Hash()); err != nil {
			return err
		}
		if err := rawdb.WriteQMDBApplied(tx, 9, a.Hash()); err != nil {
			return err
		}
		return rawdb.WriteHotStuffCommittedHead(tx, marker(p, a, a1))
	}); err != nil {
		t.Fatal(err)
	}
	bc := &BlockChain{ChainDB: db, ctx: context.Background(), qmdbEnabled: true}
	bc.currentBlock.Store(a1)
	return bc, p, a, a1
}

func alignRuleC(t *testing.T, bc *BlockChain) (uint64, types.Hash) {
	t.Helper()
	num, hash, present, err := hotstuff.NewDBCommittedChain(context.Background(), bc.ChainDB).CommittedHead()
	if err != nil || !present {
		t.Fatalf("rule C: present %v, err %v", present, err)
	}
	return num, hash
}

// Review of the committed-head port, condition 1: the startup alignment
// pulls canonical back to the applied head but never writes the marker. An
// applied head one block past the committed marker leaves the rule's C at
// the committed block, not at the applied one.
func TestAlignCanonicalKeepsMarkerBelowApplied(t *testing.T) {
	bc, p, a, _ := alignFixture(t, func(p, _, _ *block.Block) types.Hash { return p.Hash() })
	bc.alignCanonicalToAppliedOnStartup()
	if got := bc.CurrentBlock().Hash(); got != a.Hash() {
		t.Fatalf("current block %x, want the applied head %x", got, a.Hash())
	}
	if num, hash := alignRuleC(t, bc); num != 8 || hash != p.Hash() {
		t.Fatalf("rule C %d/%x, want the committed block 8/%x (applied is 9/%x)", num, hash, p.Hash(), a.Hash())
	}
	_ = bc.ChainDB.View(context.Background(), func(tx kv.Tx) error {
		if h, _ := rawdb.ReadCanonicalHash(tx, 10); h != (types.Hash{}) {
			t.Fatalf("canonical row 10 kept: %x", h)
		}
		return nil
	})
}

// A marker above the applied head is not lowered to it: the rule keeps the
// QC-backed committed block as C.
func TestAlignCanonicalKeepsMarkerAboveApplied(t *testing.T) {
	bc, _, a, a1 := alignFixture(t, func(_, _, a1 *block.Block) types.Hash { return a1.Hash() })
	bc.alignCanonicalToAppliedOnStartup()
	if got := bc.CurrentBlock().Hash(); got != a.Hash() {
		t.Fatalf("current block %x, want the applied head %x", got, a.Hash())
	}
	if num, hash := alignRuleC(t, bc); num != 10 || hash != a1.Hash() {
		t.Fatalf("rule C %d/%x, want the marker 10/%x", num, hash, a1.Hash())
	}
}

// Copyright 2026 The N42 Authors
// This file is part of the N42 library.
//
// Tests for HasAppliedBlock — the applied-state evidence probe behind the
// import-gated vote. The live failure it pins down: six validators voted a
// forked leader's block into a CommitQC because "imported" was judged by body
// presence / a nil insert error, neither of which proves the block's state was
// ever executed here.

package internal

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func TestHasAppliedBlock(t *testing.T) {
	db := newRealignTestDB(t)
	bc := &BlockChain{ChainDB: db, ctx: context.Background()}

	// Applied lineage: h8 <- h9 <- h10 (marker at h10). s10 is a stored
	// same-height sibling of h10 that was never executed here.
	mkHdr := func(n uint64, parent types.Hash, tag byte) *block.Header {
		return &block.Header{
			Number:     uint256.NewInt(n),
			ParentHash: parent,
			Difficulty: uint256.NewInt(1),
			Extra:      []byte{tag},
		}
	}
	h8 := mkHdr(8, types.Hash{0x08}, 1)
	h9 := mkHdr(9, h8.Hash(), 1)
	h10 := mkHdr(10, h9.Hash(), 1)
	s10 := mkHdr(10, h9.Hash(), 2) // sibling: same parent, different content

	tx, err := db.BeginRw(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []*block.Header{h8, h9, h10, s10} {
		rawdb.WriteHeader(tx, h)
	}
	// Committed prefix reaches 9; 10 is applied but not yet committed.
	if err := rawdb.WriteCanonicalHash(tx, h8.Hash(), 8); err != nil {
		t.Fatal(err)
	}
	if err := rawdb.WriteCanonicalHash(tx, h9.Hash(), 9); err != nil {
		t.Fatal(err)
	}
	if err := rawdb.WriteQMDBApplied(tx, 10, h10.Hash()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		hash types.Hash
		num  uint64
		want bool
	}{
		{"applied head (marker block)", h10.Hash(), 10, true},
		{"canonical below marker", h9.Hash(), 9, true},
		{"canonical deeper", h8.Hash(), 8, true},
		{"stored sibling never executed", s10.Hash(), 10, false},
		{"above the applied head", types.Hash{0x11}, 11, false},
		{"unknown hash at applied height", types.Hash{0xEE}, 10, false},
	}
	for _, c := range cases {
		if got := bc.HasAppliedBlock(c.hash, c.num); got != c.want {
			t.Errorf("%s: HasAppliedBlock = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestHasAppliedBlockBelowTheWindow: a block more than 256 below the applied
// head counts as applied if the applied lineage reaches the committed chain, and
// only the block on that chain does. A second copy of a long catch-up's first
// range then is a known block and does not reach the committed-block guard,
// which printed "CONSENSUS STATE FORKED" on a healthy node.
func TestHasAppliedBlockBelowTheWindow(t *testing.T) {
	const head, old = 600, 100
	run := func(committed uint64, appliedForksAt uint64) (own, sibling bool) {
		db := newRealignTestDB(t)
		blocks := map[uint64]*block.Block{}
		var sib *block.Block
		mk := func(n uint64, parent types.Hash, tag byte) *block.Block {
			return block.NewBlock(&block.Header{Number: uint256.NewInt(n), ParentHash: parent, Difficulty: uint256.NewInt(1), Extra: []byte{tag}}, nil).(*block.Block)
		}
		if err := db.Update(context.Background(), func(tx kv.RwTx) error {
			parent := types.Hash{0x07}
			for n := uint64(1); n <= head; n++ {
				b := mk(n, parent, 1)
				if err := rawdb.WriteBlock(tx, b); err != nil {
					return err
				}
				if err := rawdb.WriteCanonicalHash(tx, b.Hash(), n); err != nil {
					return err
				}
				if n == old {
					sib = mk(n, parent, 2)
					if err := rawdb.WriteBlock(tx, sib); err != nil {
						return err
					}
				}
				blocks[n], parent = b, b.Hash()
			}
			if committed > 0 {
				if err := rawdb.WriteHotStuffCommittedHead(tx, blocks[committed].Hash()); err != nil {
					return err
				}
			}
			applied := blocks[head].Hash()
			if appliedForksAt > 0 { // the applied state sits on a losing branch
				parent = blocks[appliedForksAt-1].Hash()
				for n := appliedForksAt; n <= head; n++ {
					b := mk(n, parent, 3)
					if err := rawdb.WriteBlock(tx, b); err != nil {
						return err
					}
					parent = b.Hash()
				}
				applied = parent
			}
			return rawdb.WriteQMDBApplied(tx, head, applied)
		}); err != nil {
			t.Fatal(err)
		}
		bc := &BlockChain{ChainDB: db, ctx: context.Background(), qmdbEnabled: true}
		return bc.HasAppliedBlock(blocks[old].Hash(), old), bc.HasAppliedBlock(sib.Hash(), old)
	}
	for _, c := range []struct {
		name              string
		committed, forkAt uint64
		want              bool
	}{
		{"committed head is the applied head", head, 0, true},
		{"committed head inside the window, above its end", head - 10, 0, true},
		{"nothing committed", 0, 0, false},
		{"committed head below the window's end", old + 1, 0, false},
		{"applied state on a branch from below the window", head, 200, false},
		{"applied state on a branch from inside the window", head, head - 20, true},
	} {
		own, sibling := run(c.committed, c.forkAt)
		if own != c.want || sibling {
			t.Errorf("%s: block %v (want %v), sibling %v (want false)", c.name, own, c.want, sibling)
		}
	}
}

// TestHasAppliedBlock_NoMarkerFallsBackToBody: chains without an applied
// marker keep the pre-gate behavior (body presence).
func TestHasAppliedBlock_NoMarkerFallsBackToBody(t *testing.T) {
	db := newRealignTestDB(t)
	bc := &BlockChain{ChainDB: db, ctx: context.Background()}

	h := &block.Header{Number: uint256.NewInt(5), Difficulty: uint256.NewInt(1)}
	tx, err := db.BeginRw(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rawdb.WriteHeader(tx, h)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if !bc.HasAppliedBlock(h.Hash(), 5) {
		t.Error("stored header without a marker should count as applied (fallback)")
	}
	if bc.HasAppliedBlock(types.Hash{0xAB}, 5) {
		t.Error("missing header without a marker must not count as applied")
	}
}

// TestKnownBlockNeedsAuthorizedReplayBelowAppliedHead pins the long-soak
// failure where canonical rows had switched to the committed branch while the
// QMDB marker had advanced two blocks down a losing branch. The winning block
// below the applied head must be replayed; skipping every known block below the
// marker leaves its first child future-queued with unknown-ancestor forever.
func TestKnownBlockNeedsAuthorizedReplayBelowAppliedHead(t *testing.T) {
	db := newRealignTestDB(t)
	mkBlock := func(n uint64, parent types.Hash, tag byte) *block.Block {
		return block.NewBlock(&block.Header{
			Number:     uint256.NewInt(n),
			ParentHash: parent,
			Difficulty: uint256.NewInt(1),
			Extra:      []byte{tag},
		}, nil).(*block.Block)
	}

	common8 := mkBlock(8, types.Hash{0x07}, 1)
	losing9 := mkBlock(9, common8.Hash(), 1)
	losing10 := mkBlock(10, losing9.Hash(), 1)
	winning9 := mkBlock(9, common8.Hash(), 2)
	winning10 := mkBlock(10, winning9.Hash(), 2)
	above := mkBlock(11, winning10.Hash(), 2)

	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		for _, b := range []*block.Block{common8, losing9, losing10, winning9, winning10} {
			if err := rawdb.WriteBlock(tx, b); err != nil {
				return err
			}
		}
		// Canonical already names the committed winner, but applied state still
		// follows losing9 -> losing10.
		if err := rawdb.WriteCanonicalHash(tx, winning9.Hash(), 9); err != nil {
			return err
		}
		return rawdb.WriteQMDBApplied(tx, 10, losing10.Hash())
	}); err != nil {
		t.Fatal(err)
	}

	bc := &BlockChain{ChainDB: db, ctx: context.Background(), qmdbEnabled: true}
	if bc.HasAppliedBlock(winning9.Hash(), 9) {
		t.Fatal("canonical winning block must not count as applied while QMDB follows the losing lineage")
	}
	cases := []struct {
		name string
		blk  block.IBlock
		want bool
	}{
		{"common ancestor", common8, false},
		{"applied ancestor", losing9, false},
		{"applied head", losing10, false},
		{"winning sibling below applied head", winning9, true},
		{"winning sibling at applied head", winning10, true},
		{"above applied head", above, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := bc.knownBlockNeedsAuthorizedReplay(tc.blk); got != tc.want {
				t.Fatalf("knownBlockNeedsAuthorizedReplay() = %v, want %v", got, tc.want)
			}
		})
	}
}

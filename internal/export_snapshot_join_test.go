// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// SnapshotJoinForTest gives tests outside this package the snapshot fixture:
// a source chain that ran on past the bundle's block.
type SnapshotJoinForTest struct {
	Config *params.ChainConfig
	Pivot  uint64
	Blocks []*block.Block // Blocks[i] is block i+1
	f      *p1Fixture
}

func NewSnapshotJoinForTest(t *testing.T) *SnapshotJoinForTest {
	t.Helper()
	f := buildSnapshotJoinFixture(t)
	return &SnapshotJoinForTest{Config: f.cfg, Pivot: f.pivot, Blocks: f.blocks, f: f}
}

// Joiner starts a new node from the bundle and brings it to block top, with
// every block below top committed.
func (s *SnapshotJoinForTest) Joiner(t *testing.T, top uint64) *BlockChain {
	t.Helper()
	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	if _, err := s.f.importInto(t, db, s.f.bundle, nil); err != nil {
		t.Fatalf("import: %v", err)
	}
	node := startP1Node(t, db, s.f.genesis, s.f.cfg, s.f.b.hs)
	for n := s.Pivot + 1; n <= top; n++ {
		s.Advance(t, node.bc, n)
	}
	return node.bc
}

// Advance brings bc from block n-1 to block n and commits block n-1.
func (s *SnapshotJoinForTest) Advance(t *testing.T, bc *BlockChain, n uint64) {
	t.Helper()
	(&p1Node{db: bc.ChainDB, bc: bc}).insert(t, s.Blocks[n-1])
	if err := bc.CommitToCanonical(s.Blocks[n-2].Hash()); err != nil {
		t.Fatalf("commit block %d: %v", n-1, err)
	}
}

// DropPivotBody leaves bc with only the header of the bundle's block, as the
// members of other clients keep it.
func (s *SnapshotJoinForTest) DropPivotBody(t *testing.T, bc *BlockChain) {
	t.Helper()
	pivot := s.Blocks[s.Pivot-1]
	if err := bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Delete(modules.BlockBody, modules.BlockBodyKey(s.Pivot, pivot.Hash()))
	}); err != nil {
		t.Fatal(err)
	}
	bc.blockCache.Remove(pivot.Hash())
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

type startupReadError struct{ kv.Tx }

func (startupReadError) GetOne(string, []byte) ([]byte, error) {
	return nil, errors.New("startup read failed")
}

func TestQMDBStartupRejectsPartialBuilder(t *testing.T) {
	bc := &BlockChain{qmdbEnabled: true}
	if err := bc.PrewarmMinerRootComputer(startupReadError{}); err == nil || !strings.Contains(err.Error(), "startup read failed") || bc.minerRC != nil {
		t.Fatal("failed load published a builder")
	}
}

func TestQMDBStartupBuilderView(t *testing.T) {
	c := newHistProofChain(t, 2, 4)
	for _, changed := range []bool{false, true} {
		bc := &BlockChain{ChainDB: c.db, ctx: context.Background()}
		bc.SetQMDBRootComputer(c.rc)
		if err := bc.PreloadMinerTree(); err != nil {
			t.Fatal(err)
		}
		staged := bc.startupMiner
		if staged == nil || bc.minerRC != nil {
			t.Fatal("builder must wait for startup repairs")
		}
		if err := c.db.Update(bc.ctx, func(tx kv.RwTx) error {
			if !changed {
				return tx.Put(modules.QMDBMeta, []byte("test-change"), []byte{1})
			}
			c.rc.SetCold(tx)
			defer c.rc.SetCold(nil)
			a := account.NewAccount()
			a.Nonce = 42
			if _, err := c.rc.ComputeRoot(map[types.Address]*account.StateAccount{histAddr(999): &a}, nil); err != nil {
				return err
			}
			_, err := c.rc.FlushTo(tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := c.db.View(bc.ctx, bc.PrewarmMinerRootComputer); err != nil {
			t.Fatal(err)
		}
		if bc.startupMiner != nil || bc.minerRC == nil || bc.minerRC == c.rc || bc.minerRC.Root() != c.rc.Root() {
			t.Fatal("builder did not match the live tree")
		}
		if changed == (bc.minerRC == staged) {
			t.Fatalf("wrong builder reuse for changed=%v", changed)
		}
	}
}

// The start after an unwind loads the builder once: the preload is skipped when
// the applied block is not the head.
func TestQMDBStartupSkipsPreloadBeforeUnwind(t *testing.T) {
	c := newHistProofChain(t, 1, 4)
	bc := &BlockChain{ChainDB: c.db, ctx: context.Background()}
	bc.SetQMDBRootComputer(c.rc)
	for _, unwind := range []bool{true, false} {
		if err := c.db.Update(bc.ctx, func(tx kv.RwTx) error {
			head := types.Hash{1}
			if unwind {
				head = types.Hash{2}
			}
			rawdb.WriteHeadBlockHash(tx, head)
			return rawdb.WriteQMDBApplied(tx, 1, types.Hash{1})
		}); err != nil {
			t.Fatal(err)
		}
		if err := bc.PreloadMinerTree(); err != nil {
			t.Fatal(err)
		}
		if (bc.startupMiner == nil) != unwind {
			t.Fatalf("unwind=%v: preloaded %v", unwind, bc.startupMiner != nil)
		}
		bc.minerRC = nil
		if err := c.db.View(bc.ctx, bc.PrewarmMinerRootComputer); err != nil {
			t.Fatal(err)
		}
		if bc.minerRC == nil || bc.minerRC.Root() != c.rc.Root() {
			t.Fatal("no builder after the start")
		}
	}
}

func TestQMDBStartupRootMismatch(t *testing.T) {
	c := newHistProofChain(t, 1, 4)
	bc := &BlockChain{ChainDB: c.db, ctx: context.Background()}
	bc.SetQMDBRootComputer(commitment.NewQMDBRootComputer())
	if err := bc.PreloadMinerTree(); err != nil {
		t.Fatal(err)
	}
	err := c.db.View(bc.ctx, bc.PrewarmMinerRootComputer)
	if !errors.Is(err, errStartupTreeMismatch) || bc.minerRC != nil {
		t.Fatalf("mismatched builder: %v", err)
	}
}

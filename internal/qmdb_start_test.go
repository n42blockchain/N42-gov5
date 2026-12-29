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
	"github.com/n42blockchain/N42/modules/state/commitment"
)

type startupReadError struct{ kv.Tx }

func (startupReadError) GetOne(string, []byte) ([]byte, error) {
	return nil, errors.New("startup read failed")
}

func TestQMDBStartupRejectsPartialBuilder(t *testing.T) {
	bc := &BlockChain{qmdbEnabled: true}
	if bc.PrewarmMinerRootComputer(startupReadError{}) || bc.minerRC != nil {
		t.Fatal("failed load published a builder")
	}
}

func TestQMDBStartupBuilderView(t *testing.T) {
	c := newHistProofChain(t, 2, 4)
	for _, changed := range []bool{false, true} {
		bc := &BlockChain{ChainDB: c.db, ctx: context.Background()}
		bc.SetQMDBRootComputer(c.rc)
		if err := c.db.View(bc.ctx, bc.PreloadMinerTree); err != nil {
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
		if err := c.db.View(bc.ctx, func(tx kv.Tx) error {
			ok, err := bc.prewarmMinerRootComputer(tx)
			if err != nil {
				return err
			}
			if !ok || bc.startupMiner != nil || bc.minerRC == c.rc || bc.minerRC.Root() != c.rc.Root() {
				t.Fatal("builder did not match the live tree")
			}
			if changed == (bc.minerRC == staged) {
				t.Fatalf("wrong builder reuse for changed=%v", changed)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestQMDBStartupRootMismatch(t *testing.T) {
	c := newHistProofChain(t, 1, 4)
	bc := &BlockChain{ChainDB: c.db, ctx: context.Background()}
	bc.SetQMDBRootComputer(commitment.NewQMDBRootComputer())
	if err := c.db.View(bc.ctx, bc.PreloadMinerTree); err != nil {
		t.Fatal(err)
	}
	err := c.db.View(bc.ctx, func(tx kv.Tx) error { _, err := bc.prewarmMinerRootComputer(tx); return err })
	if err == nil || !strings.Contains(err.Error(), "roots differ") || bc.minerRC != nil {
		t.Fatalf("mismatched builder: %v", err)
	}
}

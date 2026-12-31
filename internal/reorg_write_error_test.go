// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// brokenRwDB is a database whose write transactions fail one operation on one table.
type brokenRwDB struct {
	kv.RwDB
	op, table string
	commits   int
}

func (d *brokenRwDB) BeginRw(ctx context.Context) (kv.RwTx, error) {
	tx, err := d.RwDB.BeginRw(ctx)
	if err != nil {
		return nil, err
	}
	return &brokenRwTx{tx, d}, nil
}

type brokenRwTx struct {
	kv.RwTx
	db *brokenRwDB
}

func (t *brokenRwTx) Delete(table string, k []byte) error {
	if t.db.op == "delete" && table == t.db.table {
		return errDisk
	}
	return t.RwTx.Delete(table, k)
}

func (t *brokenRwTx) GetOne(table string, k []byte) ([]byte, error) {
	if t.db.op == "get" && table == t.db.table {
		return nil, errDisk
	}
	return t.RwTx.GetOne(table, k)
}

func (t *brokenRwTx) Commit() error {
	t.db.commits++
	return t.RwTx.Commit()
}

// TestReorgCommitsNothingAfterAFailedWrite: a reorg that can't remove the
// index entries of the old branch returns the error and commits nothing.
func TestReorgCommitsNothingAfterAFailedWrite(t *testing.T) {
	f := coreTNewChainFixture(t)
	bc := f.Chain
	n := len(f.Blocks)
	for n > 1 && len(f.Blocks[n-1].Transactions()) == 0 {
		n--
	}
	require.Greater(t, n, 1, "the fixture has a block with transactions")
	old := bc.CurrentBlock()
	oldNumber := old.Number64().Uint64()
	fork := f.Blocks[n-2].Header().(*block.Header)
	sibling := coreTBuildEmptyChildBlock(fork, 999)
	good := bc.ChainDB
	defer func() { bc.ChainDB = good }()

	for _, c := range []struct{ name, op, table string }{
		{"transaction index", "delete", modules.TxLookup},
		{"canonical hash", "delete", modules.HeaderCanonical},
		{"read of the canonical hash", "get", modules.HeaderCanonical},
	} {
		db := &brokenRwDB{RwDB: good, op: c.op, table: c.table}
		bc.ChainDB = db
		require.ErrorIs(t, bc.reorg(nil, old, sibling), errDisk, c.name)
		require.Zero(t, db.commits, c.name)
	}
	require.NoError(t, good.View(context.Background(), func(tx kv.Tx) error {
		hash, err := rawdb.ReadCanonicalHash(tx, oldNumber)
		require.NoError(t, err)
		require.Equal(t, old.Hash(), hash)
		return nil
	}))
	db := &brokenRwDB{RwDB: good}
	bc.ChainDB = db
	require.NoError(t, bc.reorg(nil, old, sibling))
	require.Equal(t, 1, db.commits)
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

var errDisk = errors.New("input/output error")

// brokenReader is a state reader whose account reads fail.
type brokenReader struct{ state.StateReader }

func (brokenReader) ReadAccountData(types.Address) (*account.StateAccount, error) {
	return nil, errDisk
}

// A block executed on a state read that failed is not a bad block: the read
// was served as an empty account.
func TestImportStateReadErrorIsNotTheBlocksFault(t *testing.T) {
	f, sender := newP1SourceChain(t)
	parent := f.genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	blk := f.b.child(parent, carried, []*transaction.Transaction{f.b.sign(&sender, 1, nil)})
	if err := f.src.db.View(context.Background(), func(tx kv.Tx) error {
		reader := brokenReader{state.NewPlainStateReader(tx)}
		_, err := f.src.bc.executeImportBlock(tx, state.New(reader), reader, state.NewNoopWriter(), blk, blk.Header().(*block.Header), nil)
		if !errors.Is(err, errDisk) || !consensus.IsInternalError(err) || errors.Is(err, consensus.ErrExecutionInvalid) {
			t.Errorf("import on a failed state read: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.src.insert(t, blk)
}

// brokenDB is a database whose read transactions fail to open, or fail to read
// from one table.
type brokenDB struct {
	kv.RwDB
	table string // "" fails to open
}

func (d *brokenDB) BeginRo(ctx context.Context) (kv.Tx, error) {
	if d.table == "" {
		return nil, errDisk
	}
	tx, err := d.RwDB.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	return &brokenTx{tx, d.table}, nil
}

type brokenTx struct {
	kv.Tx
	table string
}

func (t *brokenTx) GetOne(table string, k []byte) ([]byte, error) {
	if table == t.table {
		return nil, errDisk
	}
	return t.Tx.GetOne(table, k)
}

func (t *brokenTx) CursorDupSort(table string) (kv.CursorDupSort, error) {
	if table == t.table {
		return nil, errDisk
	}
	return t.Tx.CursorDupSort(table)
}

func requireLocalError(t *testing.T, bc *BlockChain, hash types.Hash, err error) {
	t.Helper()
	if !errors.Is(err, errDisk) || !consensus.IsInternalError(err) || errors.Is(err, consensus.ErrExecutionInvalid) {
		t.Errorf("import on a failed read: %v", err)
	}
	if bc.BadSibling(hash) {
		t.Error("the block is marked bad")
	}
}

// The parent's executed result, which a deferred header carries, cannot be read.
func TestImportExecutedResultReadErrorIsNotTheBlocksFault(t *testing.T) {
	f, sender := newP1SourceChain(t)
	parent := f.genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	b1 := f.b.child(parent, carried, []*transaction.Transaction{f.b.sign(&sender, 1, nil)})
	b2 := f.b.child(b1.Header().(*block.Header), f.src.insert(t, b1), []*transaction.Transaction{f.b.sign(&sender, 1, nil)})
	bc := f.src.bc
	if err := f.src.db.View(context.Background(), func(tx kv.Tx) error {
		ibs, r := bc.importState(context.Background(), f.src.db, tx, b2.Time(), nil)
		_, err := bc.executeImportBlock(&brokenTx{tx, modules.ExecutedResult}, ibs, r, state.NewNoopWriter(), b2, b2.Header().(*block.Header), nil)
		requireLocalError(t, bc, b2.Hash(), err)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.src.insert(t, b2)
}

// The parallel workers read through transactions and states of their own.
func TestParallelWorkerReadErrorIsNotTheBlocksFault(t *testing.T) {
	f := coreTGetChainFixture(t)
	bc := f.Chain
	parent := bc.CurrentBlock()
	ph := parent.Header().(*block.Header)
	nonces := map[types.Address]uint64{}
	if err := bc.ChainDB.View(context.Background(), func(tx kv.Tx) error {
		for _, a := range f.Senders {
			acc, err := state.NewPlainStateReader(tx).ReadAccountData(a)
			if err != nil {
				return err
			}
			if acc != nil {
				nonces[a] = acc.Nonce
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	txs := coreTBuildParallelCandidateTxs(t, f, nonces)
	h := &block.Header{ParentHash: parent.Hash(), Number: uint256.NewInt(0).Add(ph.Number, uint256.NewInt(1)), GasLimit: ph.GasLimit,
		Time: ph.Time + 10, Coinbase: ph.Coinbase, BaseFee: uint256.NewInt(1), Difficulty: uint256.NewInt(1), GasUsed: 21000 * uint64(len(txs))}
	blk := block.NewBlockFromReceipt(h, txs, nil, nil, nil).(*block.Block)
	good, proc, parallel := bc.ChainDB, bc.process, bc.parallelEVM
	defer func() { bc.ChainDB, bc.process, bc.parallelEVM = good, proc, parallel }()
	sp := NewStateProcessor(f.Config, bc, coreTFakerEngine{})
	bc.process, bc.parallelEVM = sp, true
	if !sp.ParallelApplicable(blk) {
		t.Fatal("the block does not run in parallel")
	}
	for _, table := range []string{"", modules.Account} {
		if err := good.View(context.Background(), func(tx kv.Tx) error {
			r := state.NewPlainStateReader(tx)
			bc.ChainDB = &brokenDB{good, table}
			_, err := bc.executeImportBlock(tx, state.New(r), r, state.NewNoopWriter(), blk, blk.Header().(*block.Header), nil)
			requireLocalError(t, bc, blk.Hash(), err)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// The vote check on a failed read: no verdict, checked again later.
func TestDeferredCheckReadErrorIsRetried(t *testing.T) {
	f, sender := newP1SourceChain(t)
	parent := f.genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	b1 := f.b.child(parent, carried, []*transaction.Transaction{f.b.sign(&sender, 1, nil)})
	b2 := f.b.child(b1.Header().(*block.Header), f.src.insert(t, b1), []*transaction.Transaction{f.b.sign(&sender, 1, nil)})
	bc := f.src.bc
	good := bc.ChainDB
	defer func() { bc.ChainDB = good }()
	check := func(what string, bad kv.RwDB) {
		t.Helper()
		bc.ChainDB = bad
		if checked, retry, err := bc.CheckDeferredBlock(b2); !checked || !retry || !errors.Is(err, consensus.ErrInternal) || errors.Is(err, ErrProfile1DeferredCheck) {
			t.Errorf("%s: checked %v, retry %v, %v", what, checked, retry, err)
		}
		bc.ChainDB = good
		if checked, retry, err := bc.CheckDeferredBlock(b2); !checked || retry || err != nil {
			t.Errorf("after %s: checked %v, retry %v, %v", what, checked, retry, err)
		}
	}
	check("failed read of the result", &brokenDB{good, modules.ExecutedResult})
	check("failed read of the sender", &brokenDB{good, modules.Account})
	// The headers are cached from here on, so the first one is the check's own.
	check("no transaction", &beginFails{RwDB: good, at: 1})
	check("no transaction for a worker", &beginFails{RwDB: good, at: 2})
	// A sender that the applied block did not change is a fault of the block.
	_, _, err := deferredSenderAccount(1, types.Address{1}, &preBlockReader{number: 1})
	if !errors.Is(err, errNotInChangeset) || consensus.IsInternalError(err) {
		t.Errorf("sender not in the changeset: %v", err)
	}
	f.src.insert(t, b2) // and the road of a block that is applied already
	check("no transaction, block applied", &beginFails{RwDB: good, at: 1})
	check("no transaction for a worker, block applied", &beginFails{RwDB: good, at: 2})
	check("failed read of the changeset", &brokenDB{good, modules.AccountChangeSet})
	check("failed read of the staged changeset", &brokenDB{good, modules.ChangeSetStaged})
}

// beginFails refuses the read transaction number at. The first one is that of
// the check itself, the second one that of the worker that reads the senders.
type beginFails struct {
	kv.RwDB
	at    int32
	calls atomic.Int32
}

func (d *beginFails) BeginRo(ctx context.Context) (kv.Tx, error) {
	if d.calls.Add(1) == d.at {
		return nil, errDisk
	}
	return d.RwDB.BeginRo(ctx)
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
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

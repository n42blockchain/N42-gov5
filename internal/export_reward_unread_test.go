// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

// ErrTestDisk is the error of the reads that BreakTestTable makes fail.
var ErrTestDisk = errDisk

// NewRewardTestChain returns a chain of a genesis and one block.
func NewRewardTestChain(t *testing.T) (*BlockChain, *block.Block) {
	bc, _, child := newReaderTestChain(t)
	return bc, child
}

// BreakTestTable returns db with every read of table failing.
func BreakTestTable(db kv.RwDB, table string) kv.RwDB {
	return &brokenViewDB{brokenDB{db, table}}
}

// ForgetTestBlock drops a block from the block cache.
func ForgetTestBlock(bc *BlockChain, hash types.Hash) { bc.blockCache.Remove(hash) }

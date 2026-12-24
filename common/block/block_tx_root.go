// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import (
	"unsafe"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
)

// txRootMemo is a transactions root and what it was computed from.
type txRootMemo struct {
	first *(*transaction.Transaction) // the list's backing array
	n     int
	time  uint64
	root  types.Hash
}

// TxRootOf is TxRootAt over the transactions of blk. The result is kept in a
// *Block, so the checks on a block's way to its import compute it once. The
// transactions of a block that was handed out must not be replaced in place.
func TxRootOf(blk IBlock, blockTime uint64) types.Hash {
	txs := blk.Transactions()
	b, ok := blk.(*Block)
	if !ok || b == nil {
		return TxRootAt(txs, blockTime)
	}
	first := unsafe.SliceData(txs)
	if m, _ := b.txRoot.Load().(*txRootMemo); m != nil && m.first == first && m.n == len(txs) && m.time == blockTime {
		return m.root
	}
	root := TxRootAt(txs, blockTime)
	b.txRoot.Store(&txRootMemo{first: first, n: len(txs), time: blockTime, root: root})
	return root
}

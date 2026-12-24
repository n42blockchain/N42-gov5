// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import (
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/transaction"
)

// TestTxRootOf: the kept root is the computed one, and is not used for another
// list or another time.
func TestTxRootOf(t *testing.T) {
	list := func(from, n uint64) (txs []*transaction.Transaction) {
		for i := from; i < from+n; i++ {
			txs = append(txs, transaction.NewTx(&transaction.LegacyTx{Nonce: i, Gas: 21000, GasPrice: uint256.NewInt(1), Value: uint256.NewInt(0)}))
		}
		return txs
	}
	h := &Header{Number: uint256.NewInt(1), Time: 100}
	b := NewBlock(h, list(0, 3)).(*Block)
	want := TxRootAt(b.Transactions(), 100)
	require.Equal(t, want, TxRootOf(b, 100))
	require.NotNil(t, b.txRoot.Load())
	require.Equal(t, want, TxRootOf(b, 100))

	b.body.Txs = list(5, 3)
	require.Equal(t, TxRootAt(b.Transactions(), 100), TxRootOf(b, 100))
	require.NotEqual(t, want, TxRootOf(b, 100))
	b.body.Txs = b.body.Txs[:2]
	require.Equal(t, TxRootAt(b.Transactions(), 100), TxRootOf(b, 100))

	old := TxRootBlake3Time
	defer func() { TxRootBlake3Time = old }()
	TxRootBlake3Time = 200
	require.Equal(t, TxRootAt(b.Transactions(), 200), TxRootOf(b, 200))
	require.NotEqual(t, TxRootOf(b, 100), TxRootOf(b, 200))
	require.Equal(t, TxRootAt(nil, 100), TxRootOf(NewBlock(h, nil), 100))
}

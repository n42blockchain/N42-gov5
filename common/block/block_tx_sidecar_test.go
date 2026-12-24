// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import (
	"bytes"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/rlp"
)

// TestBlockRefusesTxWithSidecar: a block holds bare blob transactions. The same
// transaction with its blobs attached has the same root, and is refused.
func TestBlockRefusesTxWithSidecar(t *testing.T) {
	one := uint256.NewInt(1)
	bare, err := transaction.NewTx(&transaction.BlobTx{ChainID: one, GasTipCap: one, GasFeeCap: one, Gas: 21000,
		Value: one, BlobFeeCap: one, BlobHashes: []types.Hash{{1}}, V: one, R: one, S: one}).EthEncoded()
	require.NoError(t, err)
	wrapped, err := rlp.EncodeToBytes([]interface{}{rlp.RawValue(bare[1:]), []transaction.Blob{},
		[]transaction.Commitment{}, []transaction.Proof{}})
	require.NoError(t, err)
	wrapped = append([]byte{bare[0]}, wrapped...)
	tx, err := transaction.DecodeEthereumTransaction(wrapped)
	require.NoError(t, err)
	require.NotNil(t, tx.BlobTxSidecar())

	decode := func(raw []byte) (error, error) {
		enc, err := rlp.EncodeToBytes(&blockRLP{Header: &Header{Number: one, Difficulty: one, BaseFee: one}, TxData: [][]byte{raw}})
		require.NoError(t, err)
		_, _, pooled := new(Block).DecodeRLPReusePool(rlp.NewStream(bytes.NewReader(enc), 0),
			func(types.Hash) *transaction.Transaction { return nil })
		return rlp.DecodeBytes(enc, new(Block)), pooled
	}
	plain, pooled := decode(bare)
	require.NoError(t, plain)
	require.NoError(t, pooled)
	plain, pooled = decode(wrapped)
	require.ErrorIs(t, plain, errTxWithSidecar)
	require.ErrorIs(t, pooled, errTxWithSidecar)
}

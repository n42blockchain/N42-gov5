// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"bytes"
	"context"
	"testing"

	"github.com/holiman/uint256"

	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

type rawTxPool struct {
	fakeTxsPool
	txs map[types.Hash]*transaction.Transaction
}

func (p *rawTxPool) GetTx(h types.Hash) *transaction.Transaction { return p.txs[h] }

func rawTestTxs() []*transaction.Transaction {
	to := types.Address{0x11}
	delegate := types.Address{0x22}
	return []*transaction.Transaction{
		transaction.NewTx(&transaction.LegacyTx{
			Nonce: 1, GasPrice: uint256.NewInt(10), Gas: 21000, To: &to,
			Value: uint256.NewInt(20), Data: []byte{1, 2},
			V: uint256.NewInt(37), R: uint256.NewInt(2), S: uint256.NewInt(3),
		}),
		transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.NewInt(1), Nonce: 2, GasTipCap: uint256.NewInt(3),
			GasFeeCap: uint256.NewInt(30), Gas: 22000, To: &to, Value: uint256.NewInt(21),
			Data: []byte{3, 4},
			V:    uint256.NewInt(1), R: uint256.NewInt(4), S: uint256.NewInt(5),
		}),
		transaction.NewTx(&transaction.SetCodeTx{
			ChainID: uint256.NewInt(1), Nonce: 4, GasTipCap: uint256.NewInt(5),
			GasFeeCap: uint256.NewInt(50), Gas: 24000, To: &to, Value: uint256.NewInt(23),
			Data: []byte{7, 8},
			AuthList: transaction.AuthorizationList{{
				ChainID: *uint256.NewInt(1), Address: delegate, Nonce: 9,
				V: uint256.NewInt(1), R: uint256.NewInt(8), S: uint256.NewInt(9),
			}},
			V: uint256.NewInt(1), R: uint256.NewInt(10), S: uint256.NewInt(11),
		}),
	}
}

func requireEIP2718(t *testing.T, label string, got hexutil.Bytes, tx *transaction.Transaction) {
	t.Helper()
	want, err := transaction.EncodeEthereumTransaction(tx)
	if err != nil {
		t.Fatalf("%s: encode: %v", label, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: raw = %x, want EIP-2718 %x", label, []byte(got), want)
	}
	dec, err := transaction.DecodeEthereumTransaction(got)
	if err != nil {
		t.Fatalf("%s: decode: %v", label, err)
	}
	if dec.Hash() != tx.Hash() {
		t.Fatalf("%s: hash %x, want %x", label, dec.Hash(), tx.Hash())
	}
}

func TestRawTransactionRPCsReturnEIP2718(t *testing.T) {
	bca := setupStorageTestAPI(t)
	txs := rawTestTxs()
	pool := &rawTxPool{txs: map[types.Hash]*transaction.Transaction{}}
	for _, tx := range txs {
		pool.txs[tx.Hash()] = tx
	}
	bca.api.txspool = pool
	genesis := makeTestBlock(types.Hash{}, 0, 1)
	hdr := &block.Header{
		ParentHash: genesis.Hash(), UncleHash: hash.EmptyUncleHash, Number: uint256.NewInt(1),
		GasLimit: 30_000_000, Time: 2, BaseFee: uint256.NewInt(1), Difficulty: uint256.NewInt(0),
	}
	blk1 := block.NewBlock(hdr, txs).(*block.Block)
	bca.api.bc = newPreciseChainStub(bca.api.chainConfig, bca.api.db, genesis, blk1)
	txAPI := NewTransactionAPI(bca.api, new(AddrLocker))
	ctx := context.Background()

	for i, tx := range txs {
		got, err := txAPI.GetRawTransactionByHash(ctx, avmcommon.Hash(tx.Hash()))
		if err != nil {
			t.Fatalf("ByHash[%d]: %v", i, err)
		}
		requireEIP2718(t, "ByHash", got, tx)

		got, err = txAPI.GetRawTransactionByBlockHashAndIndex(ctx, avmcommon.Hash(blk1.Hash()), hexutil.Uint(i))
		if err != nil {
			t.Fatalf("ByBlockHash[%d]: %v", i, err)
		}
		requireEIP2718(t, "ByBlockHashAndIndex", got, tx)

		got, err = txAPI.GetRawTransactionByBlockNumberAndIndex(ctx, jsonrpc.BlockNumber(1), hexutil.Uint(i))
		if err != nil {
			t.Fatalf("ByBlockNumber[%d]: %v", i, err)
		}
		requireEIP2718(t, "ByBlockNumberAndIndex", got, tx)
	}
}

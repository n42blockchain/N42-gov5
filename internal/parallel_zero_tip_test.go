// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/modules/state"
)

// TestParallelZeroTipDoesNotCreateFeeRecipient runs a pre-Prague block of
// plain transfers whose tips are all zero through Process and
// ProcessParallel. The fee recipient does not exist before the block and the
// block pays it nothing, so the serial path leaves it absent (the touch is
// removed as an empty account). The deferred fee credit of the parallel path
// must not leave it behind as a live empty account, which changes the state
// root.
func TestParallelZeroTipDoesNotCreateFeeRecipient(t *testing.T) {
	cfg := testStateTransitionChainConfig()
	cfg.StorageNetChangeTime = big.NewInt(0) // without it the block runs serial
	cfg.PragueTime, cfg.OsakaTime = nil, nil // pre-Prague: no block-end FinalizeTx
	coinbase := types.Address{18: 1}

	const n = 6
	keys := make([]*ecdsa.PrivateKey, n)
	senders := make([]types.Address, n)
	for i := range keys {
		k, err := crypto.GenerateKey()
		require.NoError(t, err)
		keys[i], senders[i] = k, crypto.PubkeyToAddress(k.PublicKey)
	}
	signer := transaction.NewLondonSigner(cfg.ChainID)
	var txs []*transaction.Transaction
	for i := 0; i < n; i++ {
		to := types.Address{18: 0xE0, 19: byte(i)}
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.NewInt(cfg.ChainID.Uint64()), Nonce: 0,
			GasTipCap: uint256.NewInt(0), GasFeeCap: uint256.NewInt(7), // base fee 7: tip 0
			Gas: 21_000, To: &to, Value: uint256.NewInt(1000),
		}), signer, keys[i])
		require.NoError(t, err)
		txs = append(txs, tx)
	}
	require.Greater(t, len(txs), 4)
	header := &block.Header{
		Number: uint256.NewInt(1), Time: 1, GasLimit: 30_000_000, GasUsed: n * 21_000,
		BaseFee: uint256.NewInt(7), Difficulty: uint256.NewInt(0), Coinbase: coinbase,
	}
	blk := block.NewBlock(header, txs).(*block.Block)
	seed := func(ibs *state.IntraBlockState) {
		for _, s := range senders {
			ibs.AddBalance(s, uint256.NewInt(1_000_000_000_000_000_000))
		}
	}

	serial := p7702Run(t, cfg, blk, seed, false)
	par := p7702Run(t, cfg, blk, seed, true)

	require.False(t, serial.setup, "the serial run must not use the parallel executor")
	require.True(t, par.setup, "the parallel path did not run")
	require.NotEmpty(t, serial.accounts, "serial write set is empty: harness broken")
	require.Contains(t, serial.accounts, types.Address{18: 0xE0, 19: 0}, "the transfers were not applied")
	require.NotContains(t, serial.accounts, coinbase, "serial: a zero-tip fee recipient must stay absent")
	require.Equal(t, serial.gas, par.gas, "gas")
	require.Equal(t, serial.accounts, par.accounts, "account rows")
	require.Equal(t, serial.root, par.root, "state root over the committed rows")
	require.NotEqual(t, types.Hash{}, serial.treeRoot)
	require.Equal(t, serial.treeRoot, par.treeRoot, "state root of the live tree")
}

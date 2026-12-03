// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/params"
)

// On an EIP-8037 chain with a 480M block gas limit, a transfer whose gas
// limit exceeds the block limit (1e9, still below the 2^32-1 per-transaction
// cap) is refused at admission with ErrGasLimit: the pool checks the head
// block's gas limit before the fork cap. A gas limit equal to the block
// limit is admitted (it fits only a block with no state gas before it).
func TestValidateTx_AmsterdamGasAboveBlockLimit(t *testing.T) {
	amsterdam := *params.TestChainConfig
	amsterdam.OsakaTime = big.NewInt(0)
	amsterdam.GlamsterdamTime = big.NewInt(0)

	for _, tc := range []struct {
		gas     uint64
		wantErr error
	}{
		{1_000_000_000, ErrGasLimit},
		{480_000_001, ErrGasLimit},
		{480_000_000, nil},
	} {
		pool := g49NewValidationPool()
		pool.chainconfig = &amsterdam
		pool.currentMaxGas = 480_000_000

		key, from := generateTestKey()
		pool.currentState.(*mockReadState).balances[from] = new(uint256.Int).Lsh(uint256.NewInt(1), 100)
		to := from
		to[0] ^= 0xff
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.LegacyTx{
			GasPrice: uint256.NewInt(1),
			Gas:      tc.gas,
			To:       &to,
			Value:    uint256.NewInt(1),
		}), transaction.NewLondonSigner(big.NewInt(1)), key)
		if err != nil {
			t.Fatalf("SignTx: %v", err)
		}
		tx.SetFrom(from)
		err = pool.validateTx(tx, false, nil)
		t.Logf("gas %d: %v", tc.gas, err)
		if tc.wantErr == nil && err != nil || tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
			t.Fatalf("gas %d: err = %v, want %v", tc.gas, err, tc.wantErr)
		}
	}
}

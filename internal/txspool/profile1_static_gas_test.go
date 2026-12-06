// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/params"
)

// glamsterdamP1Configs returns a native chain with Glamsterdam active from
// genesis, on Profile 1 and outside it.
func glamsterdamP1Configs() (profile1, outside *params.ChainConfig) {
	o := *params.TestChainConfig
	o.Consensus = params.HotStuffConsensus
	o.GlamsterdamTime = big.NewInt(0)
	o.AmsterdamTime = nil
	p := o
	p.N42Profile = params.N42Profile1
	return &p, &o
}

func staticGasTx(t *testing.T, gas uint64, data []byte, al transaction.AccessList) (*transaction.Transaction, types.Address) {
	key, from := generateTestKey()
	to := types.Address{0x42}
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.AccessListTx{ChainID: uint256.NewInt(1), GasPrice: uint256.NewInt(10),
		Gas: gas, To: &to, Value: uint256.NewInt(0), Data: data, AccessList: al}),
		transaction.NewLondonSigner(big.NewInt(1)), key)
	if err != nil {
		t.Fatal(err)
	}
	tx.SetFrom(from)
	return tx, from
}

func staticGasPool(cfg *params.ChainConfig, from types.Address) *TxsPool {
	pool := g49NewValidationPool()
	pool.chainconfig = cfg
	pool.currentMaxGas = 1 << 30
	pool.currentState.(*mockReadState).balances[from] = new(uint256.Int).Lsh(uint256.NewInt(1), 100)
	return pool
}

// The pool of a Profile-1 chain refuses a transaction whose gas is below the
// calldata floor and admits one at the floor; outside the profile the floor
// is not applied at admission.
func TestValidateTx_Profile1CalldataFloor(t *testing.T) {
	profile1, outside := glamsterdamP1Configs()
	data := make([]byte, 2000) // zero bytes keep the intrinsic cost below the floor
	floorRefused := func(cfg *params.ChainConfig, gas uint64) bool {
		tx, from := staticGasTx(t, gas, data, nil)
		return errors.Is(staticGasPool(cfg, from).validateTx(tx, true, nil), internal.ErrProfile1FloorGas)
	}
	// The verdict is monotone in gas: bisect for the smallest gas not refused.
	lo, hi := uint64(100_000), uint64(1<<20)
	if !floorRefused(profile1, lo) || floorRefused(profile1, hi) {
		t.Fatalf("bounds do not bracket the floor")
	}
	for hi-lo > 1 {
		mid := (lo + hi) / 2
		if floorRefused(profile1, mid) {
			lo = mid
		} else {
			hi = mid
		}
	}
	floor := hi
	if floorRefused(profile1, floor) || !floorRefused(profile1, floor-1) {
		t.Fatalf("floor %d not a boundary", floor)
	}
	tx, from := staticGasTx(t, floor, data, nil)
	if err := staticGasPool(profile1, from).validateTx(tx, true, nil); err != nil {
		t.Fatalf("at floor: err = %v", err)
	}
	if floorRefused(outside, floor-1) {
		t.Fatalf("outside the profile the floor must not be applied")
	}
}

// A Profile-1 transaction whose intrinsic cost or floor exceeds 2^24 is never
// included even when its gas limit covers it (the pool's own cap is 2^32
// from Glamsterdam); the pool refuses it, outside the profile it stays.
func TestValidateTx_Profile1ExecutionGasCap(t *testing.T) {
	profile1, outside := glamsterdamP1Configs()
	// 5000 addresses (115 KB, under the pool's size limit) cost about 20.9M
	// intrinsic gas, above 2^24, while the 29M gas limit covers it.
	al := make(transaction.AccessList, 5000)
	for i := range al {
		al[i].Address = types.Address{byte(i), byte(i >> 8), 1}
	}
	tx, from := staticGasTx(t, 29_000_000, nil, al)
	err := staticGasPool(profile1, from).validateTx(tx, true, nil)
	if !errors.Is(err, internal.ErrProfile1ExecutionGasCap) {
		t.Fatalf("profile 1: err = %v, want ErrProfile1ExecutionGasCap", err)
	}
	if err := staticGasPool(outside, from).validateTx(tx, true, nil); errors.Is(err, internal.ErrProfile1ExecutionGasCap) {
		t.Fatalf("outside the profile: err = %v", err)
	}
}

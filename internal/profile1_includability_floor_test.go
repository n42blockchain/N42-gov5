// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
)

// The EIP-7623/7976 calldata floor, which execution enforces
// (state_transition_amsterdam.go:103-109), is a stateless rule of the check:
// a transaction with gas between its intrinsic cost and its floor is refused
// (it would fail import).
func TestP1FloorDataGasIsChecked(t *testing.T) {
	key, sender := v3Key(t)
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{sender: {Balance: v3SenderBalanceWei}})
	data := make([]byte, 100)
	for i := range data {
		data[i] = 0xff
	}
	// No value, so the EIP-2780 base is 12,000 + 3,000: intrinsic
	// 15,000 + 100*16 = 16,600; floor 15,000 + 100*4*16 = 21,400.
	tx := isoundDynamic(t, r, key, 0, types.Address{0x01, 0x02}, uint256.NewInt(0), 20_000, data)
	refusedAndFails(t, r, []*transaction.Transaction{tx}, "floor data gas", ErrProfile1FloorGas, 0, ErrFloorDataGas)
}

// The cap: execution refuses max(intrinsic, floor) above TX_MAX_GAS_LIMIT
// (2^24, state_transition_amsterdam.go:112-114) whatever the gas limit; the
// check refuses it too.
func TestP1FloorAboveTxCapIsChecked(t *testing.T) {
	key, sender := v3Key(t)
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{sender: {Balance: v3SenderBalanceWei}})
	data := make([]byte, 270_000) // floor 21,000 + 270,000*64 = 17.3M > 16.78M
	for i := range data {
		data[i] = 0x01
	}
	to := types.Address{0x01, 0x02}
	tx := isoundDynamic(t, r, key, 0, to, uint256.NewInt(0), 20_000_000, data)
	refusedAndFails(t, r, []*transaction.Transaction{tx}, "intrinsic cost", ErrProfile1ExecutionGasCap, 0, ErrFloorDataGas)
}

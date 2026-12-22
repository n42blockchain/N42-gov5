// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/miner/builder"
)

// NewTxByPriceAndNonce advances the per-account slices of the map it is
// given, so a second heap built from that same map (the serial fallback after
// ErrParallelNotApplicable) loses every account's first transaction. A heap
// built from a clone taken beforehand sees all of them.
func TestClonePendingMapSurvivesHeapBuild(t *testing.T) {
	mk := func(nonce uint64) *transaction.Transaction {
		to := types.Address{9}
		return transaction.NewTx(&transaction.DynamicFeeTx{ChainID: uint256.NewInt(1), Nonce: nonce, GasTipCap: uint256.NewInt(1),
			GasFeeCap: uint256.NewInt(10), Gas: 21_000, To: &to, Value: uint256.NewInt(0)})
	}
	a, b := types.Address{1}, types.Address{2}
	pending := map[types.Address][]*transaction.Transaction{
		a: {mk(0), mk(1)},
		b: {mk(0), mk(1), mk(2)},
	}
	drain := func(m map[types.Address][]*transaction.Transaction) int {
		set := builder.NewTxByPriceAndNonce(m, uint256.NewInt(1))
		n := 0
		for set.Peek() != nil {
			n++
			set.Shift()
		}
		return n
	}
	pristine := clonePendingMap(pending)
	if got := drain(pending); got != 5 {
		t.Fatalf("first build: %d txs, want 5", got)
	}
	if got := drain(pending); got != 0 {
		t.Fatalf("rebuild from the consumed map: %d txs, want 0 (documents the hazard)", got)
	}
	if got := drain(pristine); got != 5 {
		t.Fatalf("rebuild from the clone: %d txs, want 5", got)
	}
}

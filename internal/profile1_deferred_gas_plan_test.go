// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
)

// The Profile-1 vote-time includability check (CheckDeferredBlock ->
// deferredTxPlan) bounds a block by the SUM of its transactions' gas limits,
// one dimension, while the builder and import admit by EIP-8037's two
// dimensions (CheckGasAmsterdam). Three 65,536-byte creations with gas
// 200M each are what the builder packs from five such pending creations
// (TestFillTransactionsProfile1StateGasDimension): 301.4M state gas, valid
// at import, but 600M of gas limits, so followers refuse to vote for it.
func TestProfile1DeferredPlanSumsGasLimits(t *testing.T) {
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{})
	if r.parent.GasLimit != 480_000_000 {
		t.Fatalf("profile-1 gas limit %d, want 480M", r.parent.GasLimit)
	}
	initcode := []byte{0x62, 0x01, 0x00, 0x00, 0x5f, 0xf3}
	header := func() *block.Header {
		return &block.Header{
			ParentHash: r.parent.Hash(),
			Number:     uint256.NewInt(1),
			GasLimit:   r.parent.GasLimit,
			Time:       r.parent.Time + 1,
			BaseFee:    uint256.NewInt(v3BaseFee),
		}
	}
	plan := func(n int, gas uint64, to *types.Address) error {
		r.nonce = 0
		txs := make([]*transaction.Transaction, 0, n)
		for i := 0; i < n; i++ {
			var data []byte
			if to == nil {
				data = initcode
			}
			txs = append(txs, r.sign(to, uint256.NewInt(0), gas, data))
		}
		_, err := deferredTxPlan(r.cfg, header(), txs)
		return err
	}

	// The builder's block for gas 200M: three creations, refused.
	err := plan(3, 200_000_000, nil)
	t.Logf("3 x 200M creations: %v", err)
	if err == nil || !strings.Contains(err.Error(), "exceeds its gas limit at tx 2") {
		t.Fatalf("3 x 200M: err = %v, want the gas-limit refusal at tx 2", err)
	}
	// The builder's block for gas 110M: four creations, 440M, passes.
	if err := plan(4, 110_000_000, nil); err != nil {
		t.Fatalf("4 x 110M: %v", err)
	}
	// A transfer with gas 1e9 is refused on its own.
	to := types.Address{0xbe, 0xef}
	err = plan(1, 1_000_000_000, &to)
	t.Logf("1e9 transfer: %v", err)
	if err == nil || !strings.Contains(err.Error(), "exceeds its gas limit at tx 0") {
		t.Fatalf("1e9 transfer: err = %v, want the gas-limit refusal at tx 0", err)
	}
}

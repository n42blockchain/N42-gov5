// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package ethel

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// The captured tip is a credit: summing it saturates at 2^256-1 instead of
// wrapping to a small value.
func TestCoinbaseSkipWriter_TipSaturates(t *testing.T) {
	cb := types.Address{0xcb}
	w := &coinbaseSkipWriter{StateWriter: nopStateWriter{}, coinbase: cb}
	max := new(uint256.Int).SetAllOne()
	big := func(v *uint256.Int) *account.StateAccount {
		a := account.NewAccount()
		a.Initialised = true
		a.Balance = *v
		return &a
	}
	zero := big(new(uint256.Int))
	nearMax := big(new(uint256.Int).SubUint64(max, 1))
	// Two credits of max-1 against the same base.
	for i := 0; i < 2; i++ {
		if err := w.UpdateAccountData(cb, zero, nearMax); err != nil {
			t.Fatal(err)
		}
	}
	if w.unsound {
		t.Fatal("pure credits flagged unsound")
	}
	if !w.tip.Eq(max) {
		t.Fatalf("tip = %s, want 2^256-1", w.tip.Hex())
	}
}

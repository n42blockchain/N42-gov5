// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// Balance credits saturate at 2^256-1 on every chain (n42-rs / n42-26
// parity). These tests pin each IntraBlockState credit site and the exact
// revert of a clamped credit.

func satMax() *uint256.Int { return new(uint256.Int).SetAllOne() }

func satMaxMinus(n uint64) *uint256.Int { return new(uint256.Int).SubUint64(satMax(), n) }

// withSatAccount runs fn on a fresh IntraBlockState over a DB holding addr
// with the given balance (nil: no account).
func withSatAccount(t *testing.T, addr types.Address, balance *uint256.Int, fn func(ibs *IntraBlockState)) {
	t.Helper()
	db := memdb.NewTestDB(t)
	ctx := context.Background()
	if balance != nil {
		if err := db.Update(ctx, func(tx kv.RwTx) error {
			a := account.NewAccount()
			a.Nonce = 1
			a.Balance = *balance
			orig := account.NewAccount()
			return NewPlainStateWriter(tx, tx, 1).UpdateAccountData(addr, &orig, &a)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.View(ctx, func(tx kv.Tx) error {
		fn(New(NewPlainStateReader(tx)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func wantBalance(t *testing.T, ibs *IntraBlockState, addr types.Address, want *uint256.Int, what string) {
	t.Helper()
	if got := ibs.GetBalance(addr); !got.Eq(want) {
		t.Fatalf("%s: balance = %s, want %s", what, got.Hex(), want.Hex())
	}
}

// stateObject.AddBalance: the credit to a loaded account saturates, and
// the balanceChange journal entry restores the exact prior value.
func TestAddBalanceSaturatesLoadedObject(t *testing.T) {
	addr := types.HexToAddress("0x5a70000000000000000000000000000000000001")
	withSatAccount(t, addr, satMaxMinus(1), func(ibs *IntraBlockState) {
		wantBalance(t, ibs, addr, satMaxMinus(1), "loaded") // materializes the object
		snap := ibs.Snapshot()
		ibs.AddBalance(addr, uint256.NewInt(5))
		wantBalance(t, ibs, addr, satMax(), "max-1 + 5")
		ibs.AddBalance(addr, satMax())
		wantBalance(t, ibs, addr, satMax(), "max + max")
		ibs.RevertToSnapshot(snap)
		wantBalance(t, ibs, addr, satMaxMinus(1), "after revert")
	})
}

// The balanceInc accumulator for an account not yet read: the pending sum
// saturates, so a fresh account credited max then 5 holds max, not 4.
func TestAddBalanceSaturatesPendingIncrease(t *testing.T) {
	addr := types.HexToAddress("0x5a70000000000000000000000000000000000002")
	withSatAccount(t, addr, nil, func(ibs *IntraBlockState) {
		ibs.AddBalance(addr, satMax())
		ibs.AddBalance(addr, uint256.NewInt(5))
		if bi := ibs.balanceInc[addr]; bi == nil || !bi.increase.Eq(satMax()) {
			t.Fatalf("pending increase did not saturate: %+v", bi)
		}
		wantBalance(t, ibs, addr, satMax(), "max + 5 pending")
	})
}

// A revert after a clamped pending credit restores the exact prior sum:
// subtracting the credited amount would leave max-5, not max-1.
func TestPendingIncreaseRevertAfterSaturation(t *testing.T) {
	addr := types.HexToAddress("0x5a70000000000000000000000000000000000003")
	withSatAccount(t, addr, nil, func(ibs *IntraBlockState) {
		ibs.AddBalance(addr, satMaxMinus(1))
		snap := ibs.Snapshot()
		ibs.AddBalance(addr, uint256.NewInt(5))
		ibs.RevertToSnapshot(snap)
		bi := ibs.balanceInc[addr]
		if bi == nil || !bi.increase.Eq(satMaxMinus(1)) || bi.count != 1 {
			t.Fatalf("pending increase after revert = %+v, want max-1 with count 1", bi)
		}
		wantBalance(t, ibs, addr, satMaxMinus(1), "after revert")
	})
}

// The fold of a pending increase into a loaded object saturates, and its
// revert restores the pre-fold balance exactly.
func TestPendingIncreaseFoldSaturatesAndReverts(t *testing.T) {
	addr := types.HexToAddress("0x5a70000000000000000000000000000000000004")
	withSatAccount(t, addr, satMaxMinus(1), func(ibs *IntraBlockState) {
		snap := ibs.Snapshot()
		ibs.AddBalance(addr, uint256.NewInt(5)) // unloaded: parked in balanceInc
		wantBalance(t, ibs, addr, satMax(), "fold of max-1 + 5")
		ibs.RevertToSnapshot(snap)
		wantBalance(t, ibs, addr, satMaxMinus(1), "after revert")
	})
}

// Nested snapshots across a clamp: each level restores its own value.
func TestNestedRevertAcrossSaturation(t *testing.T) {
	addr := types.HexToAddress("0x5a70000000000000000000000000000000000005")
	withSatAccount(t, addr, uint256.NewInt(10), func(ibs *IntraBlockState) {
		s0 := ibs.Snapshot()
		ibs.AddBalance(addr, satMaxMinus(20)) // pending: max-20
		s1 := ibs.Snapshot()
		ibs.AddBalance(addr, uint256.NewInt(100)) // pending saturates
		s2 := ibs.Snapshot()
		wantBalance(t, ibs, addr, satMax(), "fold") // fold 10 + max
		ibs.AddBalance(addr, uint256.NewInt(1))
		wantBalance(t, ibs, addr, satMax(), "loaded credit at max")
		ibs.RevertToSnapshot(s2)
		ibs.RevertToSnapshot(s1)
		wantBalance(t, ibs, addr, satMaxMinus(10), "s1: 10 + (max-20)")
		ibs.RevertToSnapshot(s0)
		wantBalance(t, ibs, addr, uint256.NewInt(10), "s0")
	})
}

// BenchmarkAddBalanceLoaded is the hot credit path (a loaded recipient).
func BenchmarkAddBalanceLoaded(b *testing.B) {
	db := memdb.NewTestDB(b)
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	ibs := New(NewPlainStateReader(tx))
	addr := types.HexToAddress("0x5a700000000000000000000000000000000000b0")
	ibs.CreateAccount(addr, false)
	one := uint256.NewInt(1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i&1023 == 0 {
			ibs.journal.reset()
		}
		ibs.AddBalance(addr, one)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// appliedRecheck applies child (one 21000-gas transfer at gas price 10 from
// a fresh key) on guardChain and, when preBalance >= 0, records the sender's
// pre-block account with that balance in the block's account changeset.
func appliedRecheck(t *testing.T, preBalance int64, otherRowOnly bool) (checked, retry bool, err error) {
	t.Helper()
	return appliedRecheckPruned(t, preBalance, otherRowOnly, 0)
}

// appliedRecheckPruned is appliedRecheck with the prune horizon raised to
// prunedBelow (0: never pruned).
func appliedRecheckPruned(t *testing.T, preBalance int64, otherRowOnly bool, prunedBelow uint64) (checked, retry bool, err error) {
	t.Helper()
	t.Cleanup(rawdb.ResetStatePrunedBelowForTesting)
	bc, _, child := guardChain(t, false)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	from := crypto.PubkeyToAddress(key.PublicKey)
	to := types.Address{0xbe, 0xef}
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.LegacyTx{
		Nonce: 0, GasPrice: uint256.NewInt(10), Gas: 21_000, To: &to, Value: uint256.NewInt(5),
	}), transaction.FrontierSigner{}, key)
	if err != nil {
		t.Fatal(err)
	}
	child.GasLimit = 30_000_000
	child.TxHash = block.TxRootAt([]*transaction.Transaction{tx}, child.Time) // the binding stage
	blk := block.NewBlock(child, []*transaction.Transaction{tx})

	rw, err := bc.ChainDB.BeginRw(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := rawdb.WriteQMDBApplied(rw, 11, blk.Hash()); err != nil {
		t.Fatal(err)
	}
	if prunedBelow > 0 {
		if err := rawdb.RaiseStatePrunedBelow(rw, prunedBelow); err != nil {
			t.Fatal(err)
		}
	}
	if preBalance >= 0 {
		cs := changeset.NewAccountChangeSet()
		addr := from
		if otherRowOnly {
			addr = types.Address{0x77}
		}
		acc := account.NewAccount()
		acc.Initialised = true
		acc.Balance.SetUint64(uint64(preBalance))
		if err := cs.Add(addr[:], acc.MarshalV2()); err != nil {
			t.Fatal(err)
		}
		if changeset.Packed() {
			err = changeset.AppendPacks(11, cs.Changes, func(k, v []byte) error {
				return rw.Put(modules.AccountChangePacks, k, v)
			})
		} else {
			err = changeset.EncodeAccounts(11, cs, func(k, v []byte) error {
				return rw.Put(modules.AccountChangeSet, k, v)
			})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := rw.Commit(); err != nil {
		t.Fatal(err)
	}
	return bc.CheckDeferredBlock(blk)
}

// An applied block is checked against its senders' pre-block state, read
// from the block's changeset, not passed on the header rules alone.
func TestDeferredCheckRechecksAnAppliedBlock(t *testing.T) {
	const worst = 21_000*10 + 5
	if checked, retry, err := appliedRecheck(t, worst, false); !checked || retry || err != nil {
		t.Fatalf("funded sender: checked=%v retry=%v err=%v", checked, retry, err)
	}
	checked, retry, err := appliedRecheck(t, worst-1, false)
	if !checked || retry || err == nil || !strings.Contains(err.Error(), "exceeds balance") {
		t.Fatalf("one wei short: checked=%v retry=%v err=%v, want the balance refusal", checked, retry, err)
	}
	// The changeset holds the block but not the sender: refused.
	checked, retry, err = appliedRecheck(t, worst, true)
	if !checked || retry || err == nil || !strings.Contains(err.Error(), "not in the block's changeset") {
		t.Fatalf("sender missing from the changeset: checked=%v retry=%v err=%v", checked, retry, err)
	}
	// No changeset kept for the block (a snapshot join's pivot): not a pass.
	// The block is left unchecked, so no verdict and no pre-import vote.
	checked, retry, err = appliedRecheck(t, -1, false)
	if checked || retry || !errors.Is(err, ErrAppliedBlockUnchecked) || !strings.Contains(err.Error(), "no changeset") {
		t.Fatalf("no changeset: checked=%v retry=%v err=%v, want unchecked", checked, retry, err)
	}
}

// An applied block below the prune horizon is left unchecked even when some
// of its rows survive (the pruner raises the horizon before deleting); one at
// or above the horizon is checked as usual.
func TestDeferredCheckLeavesAPrunedAppliedBlockUnchecked(t *testing.T) {
	const worst = 21_000*10 + 5
	checked, retry, err := appliedRecheckPruned(t, worst, false, 12)
	if checked || retry || !errors.Is(err, ErrAppliedBlockUnchecked) || !strings.Contains(err.Error(), "prune horizon") {
		t.Fatalf("pruned with rows: checked=%v retry=%v err=%v, want unchecked", checked, retry, err)
	}
	checked, retry, err = appliedRecheckPruned(t, -1, false, 12)
	if checked || retry || !errors.Is(err, ErrAppliedBlockUnchecked) {
		t.Fatalf("pruned without rows: checked=%v retry=%v err=%v, want unchecked", checked, retry, err)
	}
	if checked, retry, err := appliedRecheckPruned(t, worst, false, 11); !checked || retry || err != nil {
		t.Fatalf("at the horizon: checked=%v retry=%v err=%v", checked, retry, err)
	}
	checked, retry, err = appliedRecheckPruned(t, worst-1, false, 11)
	if !checked || retry || err == nil || !strings.Contains(err.Error(), "exceeds balance") {
		t.Fatalf("at the horizon, one wei short: checked=%v retry=%v err=%v", checked, retry, err)
	}
}

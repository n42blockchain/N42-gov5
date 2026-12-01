// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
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
	blk := block.NewBlock(child, []*transaction.Transaction{tx})

	rw, err := bc.ChainDB.BeginRw(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := rawdb.WriteQMDBApplied(rw, 11, blk.Hash()); err != nil {
		t.Fatal(err)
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
		if err := changeset.EncodeAccounts(11, cs, func(k, v []byte) error {
			return rw.Put(modules.AccountChangeSet, k, v)
		}); err != nil {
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
	// No changeset kept for the block: passed on the header rules, as before.
	if checked, retry, err := appliedRecheck(t, -1, false); !checked || retry || err != nil {
		t.Fatalf("no changeset: checked=%v retry=%v err=%v", checked, retry, err)
	}
}

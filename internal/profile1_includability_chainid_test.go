// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
)

// On Profile 1 a legacy transaction without a chain id (v = 27/28, which
// the London signer recovers through its Homestead fallback) is refused by
// the vote check and by the builder, before sender recovery; a legacy
// transaction with a chain id passes both.
func TestP1UnprotectedLegacyTxIsRefused(t *testing.T) {
	key, sender := v3Key(t)
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{sender: {Balance: v3SenderBalanceWei}})
	to := types.Address{0x01}
	legacy := func(s transaction.Signer) *transaction.Transaction {
		tx, err := transaction.SignNewTx(key, s, &transaction.LegacyTx{
			Nonce: 0, GasPrice: uint256.NewInt(v3BaseFee * 2), Gas: 50_000, To: &to, Value: uint256.NewInt(1),
		})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	unprotected := legacy(transaction.HomesteadSigner{})
	protected := legacy(transaction.NewEIP155Signer(r.cfg.ChainID))
	if unprotected.Protected() || !protected.Protected() {
		t.Fatal("fixture: protection flags")
	}
	for _, c := range []struct {
		name string
		tx   *transaction.Transaction
		ok   bool
	}{{"unprotected", unprotected, false}, {"protected", protected, true}} {
		hdr := isoundHeader(r)
		err := isoundCheck(r, hdr, []*transaction.Transaction{c.tx})
		t.Logf("%s: vote check %v", c.name, err)
		if c.ok != (err == nil) || (!c.ok && !errors.Is(err, ErrProfile1Unprotected)) {
			t.Fatalf("%s: vote check %v", c.name, err)
		}
		_, err = NewDeferredIncludability(r.cfg, hdr, state.NewPlainStateReader(r.tx)).Check(c.tx)
		t.Logf("%s: builder %v", c.name, err)
		if c.ok != (err == nil) || (!c.ok && !errors.Is(err, ErrDeferredNotIncludable)) {
			t.Fatalf("%s: builder %v", c.name, err)
		}
	}

	// A failed read of the sender is a fault of this node, not of the transaction.
	bad := state.NewPlainStateReader(&brokenTx{r.tx, modules.Account})
	_, err := NewDeferredIncludability(r.cfg, isoundHeader(r), bad).Check(protected)
	if !errors.Is(err, errDisk) || !errors.Is(err, consensus.ErrInternal) || errors.Is(err, ErrDeferredNotIncludable) {
		t.Fatalf("failed read of the sender: %v", err)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// The audit names what is left on the genesis accounts with money and the
// validators' balances with their sum.
func TestP1AuditMoney(t *testing.T) {
	_, tx := memdb.NewTestTx(t)
	put := func(a types.Address, wei uint64) {
		acc := account.NewAccount()
		acc.Balance = *uint256.NewInt(wei)
		enc := make([]byte, acc.EncodingLengthForStorage())
		acc.EncodeForStorage(enc)
		require.NoError(t, tx.Put(modules.Account, a[:], enc))
	}
	funder, system, v1, v2, v3 := types.Address{1}, types.Address{2}, types.Address{3}, types.Address{4}, types.Address{5}
	put(funder, 400)
	put(v1, 7)
	put(v2, 5)
	g := &conf.Genesis{
		Config: &params.ChainConfig{HotStuff: &params.HotStuffConfig{Validators: []params.HotStuffValidatorConfig{{Address: v1.Hex()}, {Address: v2.Hex()}, {Address: v3.Hex()}}}},
		Alloc:  conf.GenesisAlloc{funder: {Balance: "1000"}, system: {Balance: "0x0"}},
	}
	out, err := p1AuditMoney(tx, g)
	require.NoError(t, err)
	require.Equal(t, []string{
		"genesis account " + funder.Hex() + ": 1000 wei at block 0, 400 wei now",
		"validator " + v1.Hex() + ": 7 wei",
		"validator " + v2.Hex() + ": 5 wei",
		"validator " + v3.Hex() + ": 0 wei",
		"validators together: 12 wei",
	}, out)

	require.NoError(t, tx.Put(modules.Account, v1[:], []byte{0xff}))
	_, err = p1AuditMoney(tx, g)
	require.Error(t, err)
}

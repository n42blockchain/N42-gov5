// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// The lazy-coinbase Σtip aggregate saturates like the per-tx credits it
// stands for.
func TestFinalizeBlock_CoinbaseDeltaSaturates(t *testing.T) {
	coinbase := mkAddr(0xcb)
	outs := []TxOutput{
		{TxIdx: 0, GasUsed: 21000, CoinbaseTip: satMaxMinus(1), Status: 1},
		{TxIdx: 1, GasUsed: 21000, CoinbaseTip: uint256.NewInt(5), Status: 1},
	}
	bc, err := FinalizeBlock(NewMVHashMap(16), outs, coinbase)
	if err != nil {
		t.Fatal(err)
	}
	if !bc.CoinbaseDelta.Eq(satMax()) {
		t.Fatalf("coinbase delta = %s, want 2^256-1", bc.CoinbaseDelta.Hex())
	}
}

func TestMapApplyTarget_AddBalanceSaturates(t *testing.T) {
	addr := mkAddr(0xa1)
	m := NewMapApplyTarget()
	m.Balance[addr] = satMaxMinus(1)
	if err := m.AddBalance(addr, uint256.NewInt(5)); err != nil {
		t.Fatal(err)
	}
	if !m.Balance[addr].Eq(satMax()) {
		t.Fatalf("balance = %s, want 2^256-1", m.Balance[addr].Hex())
	}
}

func TestPlainStateBufferApplyTarget_AddBalanceSaturates(t *testing.T) {
	buf := NewPlainStateBuffer()
	target := NewPlainStateBufferApplyTarget(NewBufferedPlainStateWriterNoHistory(buf))
	coinbase := mkAddr(0xcb)
	readAcct := func(addr types.Address) (*account.StateAccount, error) {
		enc, ok := buf.accounts[addr]
		if !ok || len(enc) == 0 {
			return nil, nil
		}
		var a account.StateAccount
		if err := a.DecodeForStorage(enc); err != nil {
			return nil, err
		}
		return &a, nil
	}
	target.SetAccountReader(readAcct)
	var a account.StateAccount
	a.Initialised = true
	a.Balance = *satMaxMinus(1)
	if err := target.PutAccount(coinbase, a.MarshalV2()); err != nil {
		t.Fatal(err)
	}
	if err := target.AddBalance(coinbase, uint256.NewInt(5)); err != nil {
		t.Fatal(err)
	}
	got, err := readAcct(coinbase)
	if err != nil || got == nil {
		t.Fatalf("coinbase missing: %v", err)
	}
	if !got.Balance.Eq(satMax()) {
		t.Fatalf("balance = %s, want 2^256-1", got.Balance.Hex())
	}
}

func TestApplyBlockCommitToIBS_CoinbaseDeltaSaturates(t *testing.T) {
	coinbase := types.HexToAddress("0x5a700000000000000000000000000000000000cb")
	withSatAccount(t, coinbase, satMaxMinus(1), func(ibs *IntraBlockState) {
		bc := &BlockCommit{CoinbaseAddress: coinbase, CoinbaseDelta: uint256.NewInt(5)}
		if err := ApplyBlockCommitToIBS(bc, ibs); err != nil {
			t.Fatal(err)
		}
		wantBalance(t, ibs, coinbase, satMax(), "coinbase after Σtip")
	})
}

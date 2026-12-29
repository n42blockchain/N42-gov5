// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"math/big"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/params"
)

// timedBlockStub is a block stub with a header time of its own.
type timedBlockStub struct {
	*txpoolBlockStub
	time uint64
}

func (b *timedBlockStub) Time() uint64 { return b.time }

// amsterdamAt schedules Amsterdam at t on a copy of cfg with 8 s slots.
func amsterdamAt(cfg *params.ChainConfig, t uint64) *params.ChainConfig {
	c := *cfg
	c.AmsterdamTime = new(big.Int).SetUint64(t)
	c.GlamsterdamTime = c.AmsterdamTime
	c.HotStuff = &params.HotStuffConfig{BlockIntervalMs: 8000}
	return &c
}

// Admission judges by the time of the next slot, not by the head's (AM51).
func TestNextBlockTime(t *testing.T) {
	p1, outside := glamsterdamP1Configs()
	head := uint64(time.Now().Unix()) + 1000 // ahead of the clock: the next slot follows the head
	if got := staticGasPool(amsterdamAt(p1, 0), types.Address{1}).nextBlockTime(head); got != head+8 {
		t.Errorf("profile 1: %d, want head+8", got-head)
	}
	if got := staticGasPool(outside, types.Address{1}).nextBlockTime(head); got != head {
		t.Errorf("outside the profile: head+%d, want the head's time", got-head)
	}
	// A head behind the clock: the slot after now, on the head's grid.
	now := uint64(time.Now().Unix())
	if got := staticGasPool(amsterdamAt(p1, 0), types.Address{1}).nextBlockTime(now - 100); got < now || got > now+10 || (got-now+100)%8 != 0 {
		t.Errorf("old head: %d s from now", int64(got)-int64(now))
	}
}

// Before amsterdamTime the pool of a Profile-1 chain holds a transaction to
// Osaka's 2^24 cap and calldata floor, from it to Amsterdam's (AM51 rule 14).
func TestCheckForkGasProfile1BeforeAmsterdam(t *testing.T) {
	p1, outside := glamsterdamP1Configs()
	zeros := make([]byte, 2000)
	high, from := staticGasTx(t, 29_000_000, nil, nil)
	low, _ := staticGasTx(t, 29_000, zeros, nil) // intrinsic 29,000, EIP-7623 floor 41,000
	mid, _ := staticGasTx(t, 41_000, zeros, nil)
	for _, tc := range []struct {
		name      string
		cfg       *params.ChainConfig
		tx        *transaction.Transaction
		amsterdam bool
		ok        bool
	}{
		{"above 2^24 before T", p1, high, false, false},
		{"above 2^24 from T", p1, high, true, true},
		{"above 2^24 on an Osaka chain", outside, high, false, false},
		{"below Osaka's floor before T", p1, low, false, false},
		{"above Osaka's floor before T", p1, mid, false, true},
		{"below Amsterdam's floor from T", p1, mid, true, false},
	} {
		err := staticGasPool(tc.cfg, from).checkForkGas(tc.tx, from, true, true, true, tc.amsterdam)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

// The first Amsterdam head takes out what was admitted before T and Amsterdam
// refuses, pending and queued, and keeps the rest.
func TestReset_Profile1DropsWhatAmsterdamRefuses(t *testing.T) {
	pool, current, st, stub := r7Pool(t)
	at := uint64(time.Now().Unix()) + 1_000_000
	cfg := amsterdamAt(stub.cfg, at)
	stub.cfg = cfg
	pool.mu.Lock()
	pool.chainconfig = cfg
	pool.mu.Unlock()

	key, from := generateTestKey()
	st.balances[from] = new(uint256.Int).Lsh(uint256.NewInt(1), 100)
	to := types.Address{0x42}
	add := func(nonce, gas uint64, data []byte) *transaction.Transaction {
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.LegacyTx{Nonce: nonce,
			GasPrice: uint256.NewInt(100 * params.GWei), Gas: gas, To: &to, Value: uint256.NewInt(0), Data: data}),
			transaction.LatestSignerForChainID(cfg.ChainID), key)
		if err != nil {
			t.Fatal(err)
		}
		tx.SetFrom(from)
		if errs := pool.AddLocals([]*transaction.Transaction{tx}); errs[0] != nil {
			t.Fatalf("admit nonce %d: %v", nonce, errs[0])
		}
		return tx
	}
	zeros := make([]byte, 2000)
	keep, pend, queued := add(0, 100_000, nil), add(1, 41_000, zeros), add(5, 41_000, zeros)

	block := func(n byte, parent types.Hash, time uint64) *timedBlockStub {
		return &timedBlockStub{&txpoolBlockStub{header: &txpoolHeaderStub{number: uint256.NewInt(uint64(n)), hash: types.Hash{n}},
			body: &txpoolBodyStub{}, parentHash: parent, gasLimit: 30_000_000}, time}
	}
	last := block(2, current.header.Hash(), at-8)
	r7Reset(pool, current, last)
	for _, tx := range []*transaction.Transaction{keep, pend, queued} {
		if !pool.Has(tx.Hash()) {
			t.Fatalf("nonce %d left the pool before T", tx.Nonce())
		}
	}
	r7Reset(pool, last, block(3, last.header.Hash(), at))
	if !pool.Has(keep.Hash()) {
		t.Error("a transaction Amsterdam accepts was dropped")
	}
	if pool.Has(pend.Hash()) || pool.Has(queued.Hash()) {
		t.Error("a transaction Amsterdam refuses stayed in the pool")
	}
	if err := pool.checkForkGas(pend, from, true, true, true, true); err == nil {
		t.Errorf("setup: Amsterdam takes the transaction, %v", internal.ErrFloorDataGas)
	}
}

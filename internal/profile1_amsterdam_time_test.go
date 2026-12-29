// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/common/fixedgas"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// londonRunner is a Profile-1 chain whose next block (isoundHeader) is
// `before` seconds ahead of its Shanghai-to-Osaka time.
func londonRunner(t *testing.T, before uint64, add map[types.Address]conf.GenesisAccount) *v3Runner {
	t.Helper()
	r := amsterdamTimeRunner(t, 1_000, add)
	at := new(big.Int).SetUint64(isoundHeader(r).Time + before)
	cfg := *r.cfg
	cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime, cfg.OsakaTime = at, at, at, at
	r.cfg = &cfg
	return r
}

// AM51 rules 13 and 15: before the Shanghai-to-Osaka time S transactions run
// under London in the vote check and in execution alike, from S on under plain
// Osaka; the block's system calls work on both sides.
func TestProfile1LondonBeforeOsakaTime(t *testing.T) {
	_, sender := v3Key(t)
	sink := types.Address{0x01, 0x02}
	push0 := types.Address{0x01, 0x04}
	alloc := map[types.Address]conf.GenesisAccount{
		sender: {Balance: v3SenderBalanceWei},
		push0:  {Balance: "0", Code: []byte{0x5f, 0x00}},
	}
	ones := make([]byte, 100)
	for i := range ones {
		ones[i] = 0xff
	}
	for _, tc := range []struct {
		name    string
		to      *types.Address
		gas     uint64
		data    []byte
		status  uint64 // before S
		used    uint64 // before S
		refused error  // from S on
	}{
		{name: "limit above 2^24", to: &sink, gas: 29_000_000, status: 1, used: 21_000, refused: ErrGasLimitTooHigh},
		{name: "below the calldata floor", to: &sink, gas: 22_600, data: ones, status: 1, used: 22_600, refused: ErrIntrinsicGas},
		// 53,000 + 32 zero bytes * 4; EIP-3860 adds 2 for the word.
		{name: "creation without word gas", gas: 53_128, data: make([]byte, 32), status: 1, used: 53_128, refused: ErrIntrinsicGas},
		{name: "PUSH0", to: &push0, gas: 50_000, status: 0, used: 50_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, before := range []uint64{1, 0} {
				r := londonRunner(t, before, alloc)
				tx := r.sign(tc.to, uint256.NewInt(0), tc.gas, tc.data)
				hdr := isoundHeader(r)
				vote := isoundCheck(r, hdr, []*transaction.Transaction{tx})
				receipts, _, err, _ := isoundImport(r, hdr, []*transaction.Transaction{tx})
				if (vote == nil) != (err == nil) {
					t.Fatalf("%d s before S: vote check %v, execution %v", before, vote, err)
				}
				if before == 0 && tc.refused != nil {
					if !errors.Is(err, tc.refused) {
						t.Fatalf("from S on: %v, want %v", err, tc.refused)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%d s before S: %v", before, err)
				}
				got := receipts[0]
				if before == 1 && (got.Status != tc.status || got.GasUsed != tc.used) {
					t.Errorf("before S: status %d gas %d, want %d and %d", got.Status, got.GasUsed, tc.status, tc.used)
				}
				if before == 0 && got.Status != 1 {
					t.Errorf("from S on: status %d", got.Status)
				}
			}
		})
	}
}

// amsterdamTimeRunner is a Profile-1 chain whose next block (isoundHeader) is
// `before` seconds ahead of amsterdamTime; 0 puts it at T.
func amsterdamTimeRunner(t *testing.T, before uint64, add map[types.Address]conf.GenesisAccount) *v3Runner {
	t.Helper()
	r, _ := newV3Runner(t, add)
	at := new(big.Int).SetUint64(isoundHeader(r).Time + before)
	cfg := *r.cfg
	cfg.AmsterdamTime, cfg.GlamsterdamTime = at, at
	r.cfg = &cfg
	if got := cfg.IsGlamsterdam(isoundHeader(r).Time); got != (before == 0) {
		t.Fatalf("Amsterdam active %v, %d seconds before T", got, before)
	}
	return r
}

// AM51 rule 14: before amsterdamTime Profile 1 has Osaka's 2^24 cap and
// calldata floor, and the vote check and execution agree; at T Amsterdam's
// rules hold.
func TestProfile1GasRulesAcrossAmsterdamTime(t *testing.T) {
	key, sender := v3Key(t)
	sink := types.Address{0x01, 0x02}
	burner := types.Address{0x01, 0x03}
	alloc := map[types.Address]conf.GenesisAccount{
		sender: {Balance: v3SenderBalanceWei},
		burner: {Balance: "0", Code: []byte{0x5b, 0x5a, 0x62, 0x01, 0x00, 0x00, 0x10, 0x60, 0x00, 0x57, 0x00}}, // loop while gas > 65536
	}
	ones := make([]byte, 100)
	for i := range ones {
		ones[i] = 0xff
	}
	for _, tc := range []struct {
		name          string
		to            types.Address
		gas           uint64
		data          []byte
		usedBefore    uint64 // exact gas used before T
		refusedBefore error
		refusedAtT    error
	}{
		{name: "limit 2^24", to: sink, gas: fixedgas.MaxTxnGasLimit, usedBefore: 21_000},
		{name: "limit 29M, little use", to: sink, gas: 29_000_000, refusedBefore: ErrGasLimitTooHigh},
		{name: "limit 29M, burnt", to: burner, gas: 29_000_000, refusedBefore: ErrGasLimitTooHigh},
		// Intrinsic 21,000 + 100*16, EIP-7623's floor 21,000 + 100*40.
		{name: "one below Osaka's floor", to: sink, gas: 24_999, data: ones, refusedBefore: ErrIntrinsicGas},
		{name: "at Osaka's floor", to: sink, gas: 25_000, data: ones, usedBefore: 25_000},
		{name: "at Osaka's floor, below Amsterdam's", to: sink, gas: 41_000, data: make([]byte, 2000), usedBefore: 41_000, refusedAtT: ErrFloorDataGas},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, before := range []uint64{1, 0} {
				r := amsterdamTimeRunner(t, before, alloc)
				tx := isoundDynamic(t, r, key, 0, tc.to, uint256.NewInt(0), tc.gas, tc.data)
				hdr := isoundHeader(r)
				vote := isoundCheck(r, hdr, []*transaction.Transaction{tx})
				receipts, _, err, _ := isoundImport(r, hdr, []*transaction.Transaction{tx})
				if (vote == nil) != (err == nil) {
					t.Fatalf("%d s before T: vote check %v, execution %v", before, vote, err)
				}
				if before == 0 {
					if tc.refusedAtT != nil && !errors.Is(err, tc.refusedAtT) {
						t.Fatalf("at T: %v, want %v", err, tc.refusedAtT)
					}
					if err == nil && receipts[0].GasUsed > fixedgas.MaxTxnGasLimit {
						t.Fatalf("at T: %d regular gas used, above 2^24", receipts[0].GasUsed)
					}
					continue
				}
				if tc.refusedBefore != nil {
					if !errors.Is(err, tc.refusedBefore) {
						t.Fatalf("before T: %v, want %v", err, tc.refusedBefore)
					}
					continue
				}
				if err != nil {
					t.Fatalf("before T: %v", err)
				}
				got := receipts[0]
				if got.Status != block.ReceiptStatusSuccessful {
					t.Fatalf("before T: status %d", got.Status)
				}
				if got.GasUsed != tc.usedBefore {
					t.Fatalf("before T: gas used %d, want %d", got.GasUsed, tc.usedBefore)
				}
			}
		})
	}

	// Before S the block's gas limit is the only bound.
	r := londonRunner(t, 1, alloc)
	over := isoundDynamic(t, r, key, 0, sink, uint256.NewInt(0), isoundHeader(r).GasLimit+1, nil)
	refusedAndFails(t, r, []*transaction.Transaction{over}, "gas", nil, 0, ErrGasLimitReached)
}

// AM51 rule 9: the initcode bound of the vote check is execution's, EIP-3860's
// before T and EIP-7954's from T on.
func TestProfile1InitCodeAcrossAmsterdamTime(t *testing.T) {
	for _, tc := range []struct {
		before uint64
		size   int
		ok     bool
	}{
		{1, params.MaxInitCodeSize, true},
		{1, params.MaxInitCodeSize + 1, false},
		{0, params.MaxInitCodeSize + 1, true},
		{0, params.MaxInitCodeSizeEIP7954 + 1, false},
	} {
		_, sender := v3Key(t)
		r := amsterdamTimeRunner(t, tc.before, map[types.Address]conf.GenesisAccount{sender: {Balance: v3SenderBalanceWei}})
		tx := r.sign(nil, uint256.NewInt(0), 10_000_000, make([]byte, tc.size))
		hdr := isoundHeader(r)
		vote := isoundCheck(r, hdr, []*transaction.Transaction{tx})
		_, _, err, _ := isoundImport(r, hdr, []*transaction.Transaction{tx})
		for what, got := range map[string]error{"vote check": vote, "execution": err} {
			if tc.ok && got != nil || !tc.ok && !errors.Is(got, ErrMaxInitCodeSizeExceeded) {
				t.Errorf("%d s before T, size %d, %s: %v, want ok=%v", tc.before, tc.size, what, got, tc.ok)
			}
		}
	}
}

// AM51 rule 8: the block's system calls leave no account for the system caller
// on either side of amsterdamTime.
func TestProfile1SystemCallerAcrossAmsterdamTime(t *testing.T) {
	for _, before := range []uint64{1, 0} {
		r := amsterdamTimeRunner(t, before, nil)
		_, _, err, ibs := isoundImport(r, isoundHeader(r), nil)
		if err != nil {
			t.Fatal(err)
		}
		if ibs.Exist(state.SystemAddress) {
			t.Errorf("%d s before T: the system caller has an account", before)
		}
	}
}

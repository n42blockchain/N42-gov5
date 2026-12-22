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
	"github.com/n42blockchain/N42/params"
)

// Every entry to the parallel path refuses a block whose rules it does not
// reproduce: pre-Cancun, without the storage net-change rule, Glamsterdam.
func TestParallelRulesUnsupported(t *testing.T) {
	txs := make([]*transaction.Transaction, 5)
	for i := range txs {
		txs[i] = transaction.NewTx(&transaction.LegacyTx{Nonce: uint64(i), GasPrice: uint256.NewInt(1), Gas: 21000})
	}
	for name, tc := range map[string]struct {
		change      func(*params.ChainConfig)
		unsupported bool
	}{
		"supported":     {func(*params.ChainConfig) {}, false},
		"pre-Cancun":    {func(c *params.ChainConfig) { c.CancunBlock = nil }, true},
		"access lists":  {func(c *params.ChainConfig) { c.BALTime = big.NewInt(0) }, true},
		"Glamsterdam":   {func(c *params.ChainConfig) { c.GlamsterdamTime = big.NewInt(0) }, true},
		"no net-change": {func(c *params.ChainConfig) { c.StorageNetChangeTime = nil }, true},
		"net-change later": {func(c *params.ChainConfig) {
			c.StorageNetChangeTime = big.NewInt(1000)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := benchCancunConfig()
			tc.change(cfg)
			hdr := &block.Header{Number: uint256.NewInt(1), Time: 100, GasLimit: 30_000_000, BaseFee: uint256.NewInt(0), Difficulty: uint256.NewInt(0)}
			p := &StateProcessor{config: cfg}
			if got := parallelRulesUnsupported(cfg, hdr); got != tc.unsupported {
				t.Fatalf("parallelRulesUnsupported = %v, want %v", got, tc.unsupported)
			}
			b := block.NewBlock(hdr, txs).(*block.Block)
			if got := p.ParallelApplicable(b); got == tc.unsupported {
				t.Fatalf("ParallelApplicable = %v", got)
			}
			if !tc.unsupported {
				return
			}
			if s := p.prepStaticScan(b, hdr, nil); s == nil || s.applicable {
				t.Fatalf("the ahead preparation's scan says applicable: %+v", s)
			}
			if _, err := p.ExecuteParallelAhead(b, nil, nil); !errors.Is(err, ErrParallelNotApplicable) {
				t.Fatalf("ExecuteParallelAhead: %v", err)
			}
			if _, err := p.BuildParallel(hdr, txs, nil, nil); !errors.Is(err, ErrParallelNotApplicable) {
				t.Fatalf("BuildParallel: %v", err)
			}
			if _, err := p.BuildParallelFrames(hdr, txs, nil, nil, nil); !errors.Is(err, ErrParallelNotApplicable) {
				t.Fatalf("BuildParallelFrames: %v", err)
			}
		})
	}
}

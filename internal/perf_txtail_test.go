// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/internal/txtailcap"
	"github.com/n42blockchain/N42/params"
)

func TestPerfTxTailCapRefusesProfile1AndChain94(t *testing.T) {
	cfg := func(id int64, profile uint64) *params.ChainConfig {
		return &params.ChainConfig{ChainID: big.NewInt(id), N42Profile: profile}
	}
	for _, off := range []string{"", "0"} {
		t.Setenv(txtailcap.EnvMaxTx, off)
		if err := checkPerfTxTailCap(cfg(94, 1)); err != nil {
			t.Fatalf("%q must not refuse: %v", off, err)
		}
	}
	t.Setenv(txtailcap.EnvMaxTx, "64000000")
	if err := checkPerfTxTailCap(cfg(94, 0)); err == nil {
		t.Error("chain 94 must refuse")
	}
	if err := checkPerfTxTailCap(cfg(5, 1)); err == nil {
		t.Error("profile 1 must refuse")
	}
	if err := checkPerfTxTailCap(cfg(9442, 0)); err != nil {
		t.Errorf("perf chain: %v", err)
	}
	if err := checkPerfTxTailCap(nil); err != nil {
		t.Error(err)
	}
}

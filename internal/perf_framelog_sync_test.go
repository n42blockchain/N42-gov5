// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

func TestPerfFrameLogSyncRefusesProfile1AndChain94(t *testing.T) {
	cfg := func(id int64, profile uint64) *params.ChainConfig {
		return &params.ChainConfig{ChainID: big.NewInt(id), N42Profile: profile}
	}
	defer rawdb.SetFrameLogSyncMode("")
	rawdb.SetFrameLogSyncMode("")
	if err := checkPerfFrameLogSync(cfg(94, 1)); err != nil {
		t.Fatalf("default must not refuse: %v", err)
	}
	rawdb.SetFrameLogSyncMode("off")
	if err := checkPerfFrameLogSync(cfg(94, 0)); err == nil {
		t.Error("chain 94 must refuse")
	}
	if err := checkPerfFrameLogSync(cfg(5, 1)); err == nil {
		t.Error("profile 1 must refuse")
	}
	if err := checkPerfFrameLogSync(cfg(9442, 0)); err != nil {
		t.Errorf("perf chain: %v", err)
	}
	if err := checkPerfFrameLogSync(nil); err != nil {
		t.Error(err)
	}
}

func TestPerfFrameLogGroupRefusesProfile1AndChain94(t *testing.T) {
	cfg := func(id int64, profile uint64) *params.ChainConfig {
		return &params.ChainConfig{ChainID: big.NewInt(id), N42Profile: profile}
	}
	if err := checkPerfFrameLogGroup(cfg(94, 1)); err != nil {
		t.Fatalf("switch off must not refuse: %v", err)
	}
	defer rawdb.SetFrameLogGroupForTest(true)()
	if checkPerfFrameLogGroup(cfg(94, 0)) == nil || checkPerfFrameLogGroup(cfg(5, 1)) == nil {
		t.Error("chain 94 and profile 1 must refuse")
	}
	if err := checkPerfFrameLogGroup(cfg(9442, 0)); err != nil {
		t.Errorf("perf chain: %v", err)
	}
}

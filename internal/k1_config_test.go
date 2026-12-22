// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"math/big"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/params"
)

func TestK1PipelineRefusesProfile1AndChain94(t *testing.T) {
	cfg := func(id int64, profile uint64) *params.ChainConfig {
		return &params.ChainConfig{ChainID: big.NewInt(id), N42Profile: profile}
	}
	func() {
		defer block.SetK1PipelineForTest(false)()
		if err := checkK1PipelineConfig(cfg(94, 1)); err != nil {
			t.Fatalf("switch off must not refuse: %v", err)
		}
	}()
	defer block.SetK1PipelineForTest(true)()
	if err := checkK1PipelineConfig(cfg(5, 1)); err == nil {
		t.Fatal("Profile-1 genesis must be refused")
	}
	if err := checkK1PipelineConfig(cfg(94, 0)); err == nil {
		t.Fatal("chain 94 must be refused")
	}
	if err := checkK1PipelineConfig(cfg(5, 0)); err != nil {
		t.Fatalf("other chain: %v", err)
	}
	prev := block.UseEthereumTxRoot
	defer func() { block.UseEthereumTxRoot = prev }()
	// The refusal is wired into the chain's construction, before anything
	// else of it exists.
	if _, err := NewBlockChain(t.Context(), nil, nil, nil, nil, cfg(94, 0)); err == nil || !strings.Contains(err.Error(), block.EnvK1Pipeline) {
		t.Fatalf("NewBlockChain on chain 94: %v", err)
	}
}

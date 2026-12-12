// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/params"
)

func TestPerfS2RefusesProfile1AndChain94(t *testing.T) {
	cfg := func(id int64, profile uint64) *params.ChainConfig {
		return &params.ChainConfig{ChainID: big.NewInt(id), N42Profile: profile}
	}
	func() {
		defer frame.SetPerfS2ForTest(false, 0)()
		if err := checkPerfS2Config(cfg(94, 1)); err != nil {
			t.Fatalf("env unset must not refuse: %v", err)
		}
	}()
	defer frame.SetPerfS2ForTest(true, 64)()
	if err := checkPerfS2Config(cfg(5, 1)); err == nil {
		t.Fatal("Profile-1 genesis must be refused")
	}
	if err := checkPerfS2Config(cfg(94, 0)); err == nil {
		t.Fatal("chain 94 must be refused")
	}
	if err := checkPerfS2Config(cfg(5, 0)); err != nil {
		t.Fatalf("other chain: %v", err)
	}
	if err := checkPerfS2Config(nil); err != nil {
		t.Fatalf("nil config: %v", err)
	}
}

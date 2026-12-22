// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/internal/testhooks"
	"github.com/n42blockchain/N42/params"
)

var am41Injectors = []string{"N42_SYNC_RANGE_SERVE=off", "N42_NOCOMMIT=1"}

func am41Chain(id uint64, profile1 bool) *params.ChainConfig {
	c := &params.ChainConfig{ChainID: new(big.Int).SetUint64(id)}
	if profile1 {
		c.N42Profile = params.N42Profile1
	}
	return c
}

// No build admits an injector on the production chain id 1144 (AM41).
func TestStartupRefusesInjectorsOnChain1144(t *testing.T) {
	for _, env := range am41Injectors {
		for _, p1 := range []bool{true, false} {
			if err := checkTestHooksStartup(am41Chain(testhooks.ProductionChainID, p1), []string{env}); err == nil {
				t.Fatalf("%s accepted on chain 1144 (profile1=%v)", env, p1)
			}
		}
	}
	if err := checkTestHooksStartup(am41Chain(testhooks.ProductionChainID, true), []string{"N42_PARALLEL_WORKERS=8"}); err != nil {
		t.Fatalf("clean start refused: %v", err)
	}
}

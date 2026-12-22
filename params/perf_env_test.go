// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package params

import (
	"math/big"
	"strings"
	"testing"
)

// Every perf-only switch refuses a start on a Profile-1 genesis and on chain
// id 94, whatever its value, and none refuses any other chain.
func TestPerfOnlyEnvRefusedOnRestrictedChains(t *testing.T) {
	names := append([]string(nil), perfOnlyEnv...)
	for _, p := range perfOnlyEnvPrefixes {
		names = append(names, p+"_X")
	}
	p1 := &ChainConfig{ChainID: big.NewInt(5), N42Profile: 1}
	c94 := &ChainConfig{ChainID: big.NewInt(94)}
	other := &ChainConfig{ChainID: big.NewInt(5)}
	for _, name := range names {
		for _, v := range []string{"1", "0", ""} {
			env := []string{"PATH=/bin", name + "=" + v}
			for label, cfg := range map[string]*ChainConfig{"profile 1": p1, "chain 94": c94} {
				if err := CheckPerfOnlyEnv(cfg, env); err == nil || !strings.Contains(err.Error(), name) {
					t.Errorf("%s with %s=%q: err %v, want a refusal naming it", label, name, v, err)
				}
			}
			if err := CheckPerfOnlyEnv(other, env); err != nil {
				t.Errorf("another chain with %s=%q refused: %v", name, v, err)
			}
			if err := CheckPerfOnlyEnv(nil, env); err != nil {
				t.Errorf("nil config with %s=%q refused: %v", name, v, err)
			}
			if got := Profile1ForbiddenEnv(env); len(got) != 1 || got[0] != name {
				t.Errorf("Profile1ForbiddenEnv(%s=%q) = %v", name, v, got)
			}
		}
	}
	for _, cfg := range []*ChainConfig{p1, c94} {
		if err := CheckPerfOnlyEnv(cfg, []string{"PATH=/bin", "N42_PARALLEL_WORKERS=8"}); err != nil {
			t.Errorf("a result-neutral knob refused: %v", err)
		}
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/params"
)

// TestEffectiveTenure: the chainspec's tenure wins, the environment fills in
// for a chainspec without one, and profile 1 ignores the environment.
func TestEffectiveTenure(t *testing.T) {
	defer func(v uint64) { leaderTenure = v }(leaderTenure)
	leaderTenure = 4
	p1 := &params.ChainConfig{ChainID: big.NewInt(5), N42Profile: 1}
	other := &params.ChainConfig{ChainID: big.NewInt(5)}
	for _, c := range []struct {
		cfg  *params.ChainConfig
		spec uint64
		want uint64
	}{{other, 0, 4}, {other, 2, 2}, {p1, 0, 1}, {p1, 3, 3}, {nil, 0, 4}} {
		h := &HotStuff{config: &params.HotStuffConfig{LeaderTenure: c.spec}, chainConfig: c.cfg}
		if got := h.effectiveTenure(); got != c.want {
			t.Errorf("profile1=%v spec=%d: tenure %d, want %d", c.cfg.IsProfile1(), c.spec, got, c.want)
		}
	}
	leaderTenure = 1
	if got := (&HotStuff{config: &params.HotStuffConfig{}}).effectiveTenure(); got != 1 {
		t.Errorf("default tenure %d, want 1", got)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package params

import (
	"math/big"
	"testing"
)

// An Ethereum genesis file may give the Amsterdam fork by either name; two different
// times are refused. NormalizeConsensus alone goes on ignoring amsterdamTime outside
// Profile 1, so a stored config keeps its rules.
func TestAdoptAmsterdamTime(t *testing.T) {
	at := func(v int64) *big.Int { return big.NewInt(v) }
	for name, tc := range map[string]struct {
		cfg     ChainConfig
		want    *big.Int
		refused bool
	}{
		"amsterdam":       {ChainConfig{AmsterdamTime: at(570)}, at(570), false},
		"glamsterdam":     {ChainConfig{GlamsterdamTime: at(570)}, at(570), false},
		"both, same":      {ChainConfig{AmsterdamTime: at(570), GlamsterdamTime: at(570)}, at(570), false},
		"both, different": {ChainConfig{AmsterdamTime: at(570), GlamsterdamTime: at(571)}, at(571), true},
		"none":            {ChainConfig{}, nil, false},
		"profile 1":       {ChainConfig{N42Profile: N42Profile1, AmsterdamTime: at(570)}, nil, false},
		"profile 1, both": {ChainConfig{N42Profile: N42Profile1, AmsterdamTime: at(570), GlamsterdamTime: at(571)}, at(571), false},
	} {
		t.Run(name, func(t *testing.T) {
			if err := AdoptAmsterdamTime(&tc.cfg); (err != nil) != tc.refused {
				t.Fatalf("err = %v, want refused %v", err, tc.refused)
			}
			got := tc.cfg.GlamsterdamTime
			if (got == nil) != (tc.want == nil) || got != nil && got.Cmp(tc.want) != 0 {
				t.Fatalf("GlamsterdamTime = %v, want %v", got, tc.want)
			}
		})
	}
	stored := NormalizeConsensus(&ChainConfig{AmsterdamTime: at(570)})
	if stored.GlamsterdamTime != nil || stored.IsGlamsterdam(570) {
		t.Fatal("a stored config outside Profile 1 changed its rules")
	}
}

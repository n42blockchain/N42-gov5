// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"strings"
	"testing"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/params"
)

// The genesis of a Profile-1 chain is not written in a packed form: init is
// refused before it touches the store (the transaction here is nil).
func TestGenesisRefusesPacksOnProfile1(t *testing.T) {
	defer changeset.SetPackedForTest(true)()
	g := &GenesisBlock{GenesisConfig: &conf.Genesis{Config: &params.ChainConfig{N42Profile: params.N42Profile1}}}
	if _, _, err := g.WriteGenesisState(nil); err == nil || !strings.Contains(err.Error(), "perf-only switch refused") {
		t.Fatal(err)
	}
}

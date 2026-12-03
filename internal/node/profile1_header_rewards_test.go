// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal"
)

// The vote check's binding stage computes a Profile-1 block's rewards from
// the header (internal.Profile1HeaderRewards); they must be exactly the
// rewards the engine pays at execution, as the node wires it.
func TestProfile1HeaderRewardsMatchEngineFinalize(t *testing.T) {
	cfg := followerTestChainConfig()
	engine, err := resolveN42ConsensusEngine(&conf.Config{ChainCfg: cfg}, nil)
	if err != nil {
		t.Fatal(err)
	}
	executed, _ := executeFollowerTestBlock(t, engine)
	header := &block.Header{
		Number:     uint256.NewInt(1),
		Difficulty: uint256.NewInt(0),
		Coinbase:   types.HexToAddress("0x1111111111111111111111111111111111111111"),
		Time:       1,
	}
	fromHeader, ok := internal.Profile1HeaderRewards(cfg, header)
	if !ok {
		t.Fatal("rewards not computable from the header")
	}
	if got, want := hash.DeriveSha(block.Rewards(fromHeader)), hash.DeriveSha(block.Rewards(executed)); got != want || len(executed) != 2 {
		t.Fatalf("header rewards root %x (%d), executed %x (%d)", got, len(fromHeader), want, len(executed))
	}
}

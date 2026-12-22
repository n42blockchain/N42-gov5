// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/params"
)

// The node's HotStuff engine carries the datadir, so a datadir holding the
// AM50 restore-failure marker builds no consensus engine (the mining start
// path, authorizeMiningEngine -> InitEngineFromConfig -> InitEngine).
func TestHotStuffEngineRefusesTheAM50MarkerDatadir(t *testing.T) {
	dir := t.TempDir()
	if err := hotstuff.WriteRestoreFailureMarker(dir, "test"); err != nil {
		t.Fatal(err)
	}
	engine, err := resolveN42ConsensusEngine(&conf.Config{
		ChainCfg: &params.ChainConfig{Consensus: params.HotStuffConsensus},
		NodeCfg:  conf.NodeConfig{DataDir: dir},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	hs, ok := resolveHotStuffEngine(engine)
	if !ok {
		t.Fatal("no hotstuff engine")
	}
	if hs.DataDir() != dir {
		t.Fatalf("datadir %q not wired", hs.DataDir())
	}
	sk, err := bls.RandKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := types.Address{1}
	hs.Authorize(addr, sk)
	vals := []hotstuff.ValidatorInfo{{Address: addr, PublicKey: sk.PublicKey()}}
	if err := hs.InitEngine(vals, 0); !errors.Is(err, hotstuff.ErrRestoreFailureMarker) {
		t.Fatalf("engine built with the marker present: %v", err)
	}
	if hs.Engine() != nil {
		t.Fatal("engine exists")
	}
}

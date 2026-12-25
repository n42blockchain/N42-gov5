// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/params"
)

// A floor without --engine.miner refuses the start before the datadir is
// touched and names both flags. Zero is a valid floor (a key that never
// signed), so it is refused like any other.
func TestNewNodeRefusesVoteFloorWithoutMiner(t *testing.T) {
	for _, floor := range []uint64{0, 42} {
		cfg := nodeTMinimalConfig(t.TempDir())
		cfg.NodeCfg.ConsensusVoteFloor = &floor
		n, err := NewNode(nodeTNewContext(), cfg)
		if err == nil {
			n.Close()
			t.Fatalf("floor %d without --engine.miner accepted", floor)
		}
		for _, want := range []string{"--consensus.vote-floor", "without --engine.miner"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("message lacks %q: %v", want, err)
			}
		}
		if _, err := os.Stat(filepath.Join(cfg.NodeCfg.DataDir, "chaindata")); !os.IsNotExist(err) {
			t.Fatalf("refused start opened the chain database: %v", err)
		}
	}
}

// A validator of a chain without HotStuff has no vote floor either.
func TestNewNodeRefusesVoteFloorOnOtherConsensus(t *testing.T) {
	floor := uint64(42)
	cfg := nodeTMinimalConfig(t.TempDir())
	cfg.NodeCfg.Miner = true
	cfg.Miner.Etherbase = "0x00000000000000000000000000000000001234"
	cfg.NodeCfg.ConsensusVoteFloor = &floor
	n, err := NewNode(nodeTNewContext(), cfg)
	if err == nil {
		n.Close()
		t.Fatal("vote floor accepted on a chain without HotStuff")
	}
	if !strings.Contains(err.Error(), "--consensus.vote-floor 42 refused") || !strings.Contains(err.Error(), "consensus") {
		t.Fatalf("message: %v", err)
	}
}

// Start refuses a floor that reached it although no HotStuff service runs.
func TestStartRefusesVoteFloorWithoutService(t *testing.T) {
	cfg := nodeTMinimalConfig(t.TempDir())
	n, err := NewNode(nodeTNewContext(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	floor := uint64(42)
	n.config.NodeCfg.ConsensusVoteFloor = &floor
	if err := n.Start(); !errors.Is(err, errVoteFloorNoService) {
		t.Fatalf("Start = %v, want %v", err, errVoteFloorNoService)
	}
}

func TestStartRefusesReplayHeadWithoutService(t *testing.T) {
	cfg := nodeTMinimalConfig(t.TempDir())
	n, err := NewNode(nodeTNewContext(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	n.config.NodeCfg.ConsensusFirstStartHead = "7:0x" + strings.Repeat("ab", 32)
	if err := n.Start(); !errors.Is(err, errFirstStartNoService) {
		t.Fatalf("Start = %v, want %v", err, errFirstStartNoService)
	}
}

func TestFirstStartHeadFlag(t *testing.T) {
	hash := "0x" + strings.Repeat("ab", 32)
	head := "7:" + hash
	for _, c := range []struct {
		value string
		miner bool
		want  string
	}{
		{"", false, ""}, {head, true, ""},
		{head, false, "without --engine.miner"},
		{hash, true, "want <number>"}, {":" + hash, true, "want <number>"}, {"0x7:" + hash, true, "want <number>"}, {"-1:" + hash, true, "want <number>"},
		{"7:" + hash[2:], true, "want <number>"}, {head[:64], true, "want <number>"}, {head + ":1", true, "want <number>"}, {"7:0x" + strings.Repeat("zz", 32), true, "want <number>"},
	} {
		err := checkFirstStartHead(&conf.NodeConfig{Miner: c.miner, ConsensusFirstStartHead: c.value})
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%q miner %v: %v, want %q", c.value, c.miner, err, c.want)
		}
	}
	cfg := nodeTMinimalConfig(t.TempDir())
	cfg.NodeCfg.ConsensusFirstStartHead = head
	if _, err := NewNode(nodeTNewContext(), cfg); err == nil || !strings.Contains(err.Error(), "--consensus.first-start-head refused") {
		t.Errorf("NewNode of a follower: %v", err)
	}
	err := checkVoteFloorConsensus(&conf.NodeConfig{Miner: true, ConsensusFirstStartHead: head}, &params.ChainConfig{Consensus: params.Faker})
	if err == nil || !strings.Contains(err.Error(), "--consensus.first-start-head refused") {
		t.Errorf("other consensus: %v", err)
	}
}

func TestVoteFloorChecksAllowOtherStarts(t *testing.T) {
	floor := uint64(42)
	hs := &params.ChainConfig{Consensus: params.HotStuffConsensus}
	for _, c := range []struct {
		name  string
		node  conf.NodeConfig
		chain *params.ChainConfig
	}{
		{"follower without the flag", conf.NodeConfig{}, hs},
		{"validator without the flag", conf.NodeConfig{Miner: true}, hs},
		{"other consensus without the flag", conf.NodeConfig{Miner: true}, &params.ChainConfig{Consensus: params.Faker}},
		{"validator with the flag", conf.NodeConfig{Miner: true, ConsensusVoteFloor: &floor}, hs},
	} {
		if err := checkVoteFloorNeedsMiner(&c.node); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if err := checkVoteFloorConsensus(&c.node, c.chain); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

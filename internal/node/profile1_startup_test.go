// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package node

import (
	"errors"
	"flag"
	"strings"
	"testing"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/params"
)

func profile1StartupConfig() (*conf.Config, *params.ChainConfig) {
	chain := &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{
		GasLimit: 480000000, BlockIntervalMs: 500,
	}}
	cfg := &conf.Config{P2PCfg: &conf.P2PConfig{}}
	cfg.Miner.GasCeil = 30000000
	cfg.Miner.BlockIntervalMs = 2000
	return cfg, chain
}

func TestProfile1StartupTakesMinerValuesFromGenesis(t *testing.T) {
	cfg, chain := profile1StartupConfig()
	if err := enforceProfile1Startup(nil, cfg, chain, []string{"N42_PARALLEL_WORKERS=8"}); err != nil {
		t.Fatalf("clean start refused: %v", err)
	}
	if cfg.Miner.GasCeil != 480000000 || cfg.Miner.BlockIntervalMs != 500 {
		t.Fatalf("miner gasCeil %d interval %d, want the genesis values", cfg.Miner.GasCeil, cfg.Miner.BlockIntervalMs)
	}
}

func TestProfile1StartupRefusesEnvOverrides(t *testing.T) {
	cfg, chain := profile1StartupConfig()
	err := enforceProfile1Startup(nil, cfg, chain, []string{"N42_HOTSTUFF_ROTATE_ON_TIMEOUT=1", "N42_MAX_GOSSIP_MB=64"})
	if err == nil || !strings.Contains(err.Error(), "N42_HOTSTUFF_ROTATE_ON_TIMEOUT") || !strings.Contains(err.Error(), "N42_MAX_GOSSIP_MB") {
		t.Fatalf("env overrides: %v", err)
	}
	if cfg.Miner.GasCeil != 30000000 {
		t.Fatal("refused start still rewrote the miner config")
	}
}

func TestProfile1StartupRefusesFlags(t *testing.T) {
	cfg, chain := profile1StartupConfig()
	set := flag.NewFlagSet("n42", flag.ContinueOnError)
	gasCeil := &cli.Uint64Flag{Name: "miner.gasceil", Value: 30000000}
	interval := &cli.Uint64Flag{Name: "block-interval-ms", Value: 2000}
	for _, f := range []cli.Flag{gasCeil, interval} {
		if err := f.Apply(set); err != nil {
			t.Fatal(err)
		}
	}
	if err := set.Parse([]string{"--miner.gasceil", "100", "--block-interval-ms", "100"}); err != nil {
		t.Fatal(err)
	}
	ctx := cli.NewContext(cli.NewApp(), set, nil)
	err := enforceProfile1Startup(ctx, cfg, chain, nil)
	if err == nil || !strings.Contains(err.Error(), "--miner.gasceil") || !strings.Contains(err.Error(), "--block-interval-ms") {
		t.Fatalf("flag overrides: %v", err)
	}

	cfg, chain = profile1StartupConfig()
	cfg.P2PCfg.GenesisHashOverride = "0x01"
	if err := enforceProfile1Startup(nil, cfg, chain, nil); err == nil || !strings.Contains(err.Error(), "genesis hash override") {
		t.Fatalf("config-file genesis override: %v", err)
	}
}

// v1.3.1 G8: a profile-1 validator without a persistent datadir refuses to
// start; a fresh persistent datadir (no journal yet, AM43) and a
// non-validator without one are not refused here.
func TestProfile1ValidatorNeedsPersistentDatadir(t *testing.T) {
	cfg, chain := profile1StartupConfig()
	cfg.NodeCfg.Miner = true
	cfg.NodeCfg.DataDir = ""
	cfg.NodeCfg.KeyStoreDir = ""
	if err := enforceProfile1Startup(nil, cfg, chain, nil); err == nil || !strings.Contains(err.Error(), "data.dir") {
		t.Fatalf("validator without a datadir: %v", err)
	}
	// An explicit keystore does not make the in-memory chaindata durable.
	cfg, chain = profile1StartupConfig()
	cfg.NodeCfg.Miner = true
	cfg.NodeCfg.DataDir = "  "
	cfg.NodeCfg.KeyStoreDir = t.TempDir()
	if err := enforceProfile1Startup(nil, cfg, chain, nil); err == nil {
		t.Fatal("validator with a keystore but no datadir started")
	}
	// Fresh, empty, persistent datadir: allowed (AM43 governs the vote floor).
	cfg, chain = profile1StartupConfig()
	cfg.NodeCfg.Miner = true
	cfg.NodeCfg.DataDir = t.TempDir()
	cfg.NodeCfg.KeyStoreDir = ""
	if err := enforceProfile1Startup(nil, cfg, chain, nil); err != nil {
		t.Fatalf("fresh persistent datadir refused: %v", err)
	}
	// A non-validator without a datadir is not refused here.
	cfg, chain = profile1StartupConfig()
	cfg.NodeCfg.Miner = false
	cfg.NodeCfg.DataDir = ""
	if err := enforceProfile1Startup(nil, cfg, chain, nil); err != nil {
		t.Fatalf("non-validator refused: %v", err)
	}
}

func TestProfile1StartupRefusesAncientDB(t *testing.T) {
	cfg, chain := profile1StartupConfig()
	cfg.NodeCfg.AncientDB = true
	err := enforceProfile1Startup(nil, cfg, chain, nil)
	if err == nil || !strings.Contains(err.Error(), "ancient_db (freezer) is not supported on Profile 1") {
		t.Fatalf("ancient_db on Profile 1: %v", err)
	}
	if cfg.Miner.GasCeil != 30000000 {
		t.Fatal("refused start still rewrote the miner config")
	}
	cfg.NodeCfg.AncientDB = false
	if err := enforceProfile1Startup(nil, cfg, chain, nil); err != nil {
		t.Fatalf("ancient_db off refused: %v", err)
	}
}

func TestProfile1StartupRefusesParallelEVM(t *testing.T) {
	cfg, chain := profile1StartupConfig()
	cfg.NodeCfg.ParallelEVM = true
	err := enforceProfile1Startup(nil, cfg, chain, nil)
	if !errors.Is(err, errProfile1ParallelEVM) || !strings.Contains(err.Error(), "parallel_evm (Block-STM) is not supported on Profile 1") {
		t.Fatalf("parallel_evm on Profile 1: %v", err)
	}
	if cfg.Miner.GasCeil != 30000000 {
		t.Fatal("refused start still rewrote the miner config")
	}
	cfg.NodeCfg.ParallelEVM = false
	if err := enforceProfile1Startup(nil, cfg, chain, nil); err != nil {
		t.Fatalf("parallel_evm off refused: %v", err)
	}
}

func TestParallelEVMCheckLeavesOtherChainsAlone(t *testing.T) {
	on := &conf.NodeConfig{ParallelEVM: true}
	for _, chain := range []*params.ChainConfig{nil, {}, {N42Profile: 2}} {
		if err := checkProfile1ParallelEVM(chain, on); err != nil {
			t.Fatalf("non-Profile-1 chain %+v refused: %v", chain, err)
		}
	}
	if err := checkProfile1ParallelEVM(&params.ChainConfig{N42Profile: params.N42Profile1}, on); err == nil {
		t.Fatal("Profile 1 with parallel_evm accepted")
	}
}

func TestProfile1StartupRefusesNoSync(t *testing.T) {
	cfg, chain := profile1StartupConfig()
	err := enforceProfile1Startup(nil, cfg, chain, []string{"NO_SYNC=true"})
	if err == nil {
		t.Fatal("Profile 1 started with NO_SYNC=true")
	}
	for _, want := range []string{"profile-1 chain", "unset: NO_SYNC (", "without fsync", "vote records"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("message lacks %q: %v", want, err)
		}
	}
	if cfg.Miner.GasCeil != 30000000 {
		t.Fatal("refused start still rewrote the miner config")
	}
	for _, environ := range [][]string{nil, {"NO_SYNC=false"}, {"NO_SYNC="}} {
		cfg, chain = profile1StartupConfig()
		if err := enforceProfile1Startup(nil, cfg, chain, environ); err != nil {
			t.Fatalf("%q refused: %v", environ, err)
		}
	}
}

func TestProfile1ValidatorDoesNotServeState(t *testing.T) {
	for _, tc := range []struct{ miner, serve, refused bool }{
		{false, false, false}, {false, true, false}, {true, false, false}, {true, true, true},
	} {
		cfg, chain := profile1StartupConfig()
		cfg.NodeCfg.Miner, cfg.NodeCfg.SyncServeState = tc.miner, tc.serve
		cfg.NodeCfg.DataDir, cfg.NodeCfg.KeyStoreDir = t.TempDir(), ""
		err := enforceProfile1Startup(nil, cfg, chain, nil)
		if (err != nil) != tc.refused {
			t.Errorf("miner %v, serve state %v: %v", tc.miner, tc.serve, err)
		}
		if tc.refused && err != nil && !strings.Contains(err.Error(), "--sync.serve-state") {
			t.Errorf("the refusal does not name the flag: %v", err)
		}
	}
}

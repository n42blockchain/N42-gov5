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
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// builtInStartChains lists every built-in chain name a start accepts, with
// the execution profile that supports it.
var builtInStartChains = []struct{ name, profile string }{
	{"mainnet", "n42"},
	{"testnet", "n42"},
	{"mainnet_compat", "n42"},
	{"mainnet_v2", "n42"},
	{"mainnet_qmdb", "n42"},
	{"mainnet_qmdb_staggered", "n42"},
	{"qs_epoch_test", "n42"},
	{"h2_interop_test", "n42"},
	{"eth-mainnet", "eth"},
	{"eth-sepolia", "eth"},
	{"eth-testnet", "eth"},
}

// p1StoredDatadir writes the Profile-1 test genesis as init does (genesis
// block + stored config) into a fresh database and returns what a start reads
// back: the stored config, the stored genesis block and its hash. No
// datadir network manifest is written.
func p1StoredDatadir(t *testing.T) (*params.ChainConfig, block.IBlock, types.Hash) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(am39NodeDir, "genesis-mxa1-am39.json"))
	if err != nil {
		t.Fatal(err)
	}
	g := new(conf.Genesis)
	if err := json.Unmarshal(raw, g); err != nil {
		t.Fatal(err)
	}
	tx := memdb.BeginRw(t, memdb.NewTestDB(t))
	blk, err := WriteGenesisBlock(tx, g)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := rawdb.ReadChainConfig(tx, blk.Hash())
	if err != nil || stored == nil || stored.N42Profile != params.N42Profile1 {
		t.Fatalf("stored config %+v err %v, want a Profile-1 config", stored, err)
	}
	gen, err := rawdb.ReadBlockByHash(tx, blk.Hash())
	if err != nil || gen == nil {
		t.Fatalf("read stored genesis: %v", err)
	}
	return stored, gen, blk.Hash()
}

// startResolve runs the NewNode config-resolution steps that precede the
// network: built-in refusal, stored-vs-compiled choice, datadir binding.
func startResolve(t *testing.T, dataDir, chain, profileName string, stored *params.ChainConfig, genesisHash types.Hash) (*params.ChainConfig, error) {
	t.Helper()
	profile, err := params.ResolveExecutionProfile(profileName)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &conf.Config{}
	cfg.NodeCfg.DataDir = dataDir
	cfg.NodeCfg.Chain = chain
	cfg.NodeCfg.Profile = profile.String()
	configured, err := resolveConfiguredGenesis(cfg, profile)
	if err != nil {
		t.Fatalf("%s: resolveConfiguredGenesis: %v", chain, err)
	}
	if err := params.RefuseBuiltInProfile1(chain, configured.chainConfig); err != nil {
		return nil, err
	}
	chainConfig, err := resolveStoredChainConfig(chain, stored, configured)
	if err != nil {
		return nil, err
	}
	if err := ensureDataDirNetworkBinding(cfg, chainConfig, genesisHash); err != nil {
		return nil, err
	}
	return chainConfig, nil
}

// TestManifestlessProfile1RefusesBuiltInChains: a Profile-1 datadir without
// a network manifest started with any built-in chain name is refused before
// the compiled chainspec can replace the stored config, and no manifest is
// written for the requested chain.
func TestManifestlessProfile1RefusesBuiltInChains(t *testing.T) {
	stored, _, hash := p1StoredDatadir(t)
	for _, c := range builtInStartChains {
		dir := t.TempDir()
		_, err := startResolve(t, dir, c.name, c.profile, stored, hash)
		if err == nil {
			t.Fatalf("--chain %s on a manifest-less Profile-1 datadir: started, want refusal", c.name)
		}
		if !errors.Is(err, ErrDatadirNetworkMismatch) ||
			!strings.Contains(err.Error(), "n42Profile 1") ||
			!strings.Contains(err.Error(), "chain id 1144") ||
			!strings.Contains(err.Error(), `"`+c.name+`"`) {
			t.Fatalf("--chain %s: error %v, want a refusal naming profile, chain id and requested chain", c.name, err)
		}
		if m, err := readDataDirNetworkManifest(dir); err != nil || m != nil {
			t.Fatalf("--chain %s: refused start left manifest %+v (err %v)", c.name, m, err)
		}
	}
}

// TestManifestlessProfile1PrivateStarts: the same datadir started with
// --chain private runs from its stored config, passes the Profile-1 start
// checks and is bound to the private chain.
func TestManifestlessProfile1PrivateStarts(t *testing.T) {
	stored, gen, hash := p1StoredDatadir(t)
	dir := t.TempDir()
	chainConfig, err := startResolve(t, dir, "private", "n42", stored, hash)
	if err != nil {
		t.Fatalf("--chain private: %v", err)
	}
	if chainConfig != stored {
		t.Fatal("--chain private did not run the stored config")
	}
	if err := chainConfig.ValidateProfile1(); err != nil {
		t.Fatalf("ValidateProfile1: %v", err)
	}
	if err := checkProfile1GenesisDigest(chainConfig, gen); err != nil {
		t.Fatalf("genesis digest: %v", err)
	}
	m, err := readDataDirNetworkManifest(dir)
	if err != nil || m == nil || m.Chain != "private" || m.ChainID != "1144" || m.GenesisHash != hash.Hex() {
		t.Fatalf("manifest %+v err %v, want private chain 1144 bound to the stored genesis", m, err)
	}
}

// TestManifestProfile1BindingUnchanged: with the manifest init writes, the
// private start still works and a built-in name is still refused.
func TestManifestProfile1BindingUnchanged(t *testing.T) {
	stored, _, hash := p1StoredDatadir(t)
	dir := t.TempDir()
	initCfg := &conf.Config{}
	initCfg.NodeCfg.DataDir = dir
	initCfg.NodeCfg.Chain = "private"
	initCfg.NodeCfg.Profile = "n42"
	if err := PersistDataDirNetworkBinding(initCfg, stored, hash); err != nil {
		t.Fatal(err)
	}
	if _, err := startResolve(t, dir, "private", "n42", stored, hash); err != nil {
		t.Fatalf("--chain private with manifest: %v", err)
	}
	if _, err := startResolve(t, dir, "mainnet", "n42", stored, hash); !errors.Is(err, ErrDatadirNetworkMismatch) {
		t.Fatalf("--chain mainnet with manifest: error %v, want refusal", err)
	}
}

// TestResolveStoredChainConfigNonProfileUnchanged: chains that declare no
// N42 profile keep the existing choice — compiled spec for built-ins, stored
// copy for private — with or without a manifest.
func TestResolveStoredChainConfigNonProfileUnchanged(t *testing.T) {
	legacy := &params.ChainConfig{ChainID: big.NewInt(94), Consensus: params.AposConsensu}
	builtIn := configuredGenesis{chainConfig: params.MainnetChainConfig}
	got, err := resolveStoredChainConfig("mainnet", legacy, builtIn)
	if err != nil || got != params.MainnetChainConfig {
		t.Fatalf("legacy datadir --chain mainnet: got %p err %v, want the compiled mainnet spec", got, err)
	}
	private := configuredGenesis{chainConfig: &params.ChainConfig{}, isPrivate: true}
	if got, err := resolveStoredChainConfig("private", legacy, private); err != nil || got != legacy {
		t.Fatalf("legacy datadir --chain private: got %p err %v, want the stored config", got, err)
	}
	if got, err := resolveStoredChainConfig("mainnet", nil, builtIn); err != nil || got != nil {
		t.Fatalf("empty datadir: got %p err %v, want nil", got, err)
	}

	dir := t.TempDir()
	got, err = startResolve(t, dir, "mainnet", "n42", legacy, params.MainnetGenesisHash)
	if err != nil || got != params.MainnetChainConfig {
		t.Fatalf("manifest-less legacy datadir --chain mainnet: got %p err %v", got, err)
	}
	if m, err := readDataDirNetworkManifest(dir); err != nil || m == nil || m.Chain != "mainnet" {
		t.Fatalf("legacy manifest %+v err %v, want mainnet", m, err)
	}
}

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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

const am39NodeDir = "../testdata/profile1/am39"

// am39StoreAndLoad writes a genesis as init does and reads back what a node
// start reads: the stored config and the stored genesis block.
func am39StoreAndLoad(t *testing.T, name string, mutateStored func(*params.ChainConfig)) (*params.ChainConfig, block.IBlock) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(am39NodeDir, name))
	if err != nil {
		t.Fatal(err)
	}
	g := new(conf.Genesis)
	if err := json.Unmarshal(raw, g); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	g.Config = params.NormalizeConsensus(g.Config)
	params.ApplyStateCommitmentPreset(g.Config, params.StateCommitmentPresetQMDB)

	tx := memdb.BeginRw(t, memdb.NewTestDB(t))
	blk, err := WriteGenesisBlock(tx, g)
	if err != nil {
		t.Fatal(err)
	}
	if mutateStored != nil {
		mutateStored(g.Config)
	}
	if err := WriteChainConfig(tx, blk.Hash(), g); err != nil {
		t.Fatal(err)
	}
	stored, err := rawdb.ReadChainConfig(tx, blk.Hash())
	if err != nil || stored == nil {
		t.Fatalf("read stored config: %v", err)
	}
	gen, err := rawdb.ReadBlockByHash(tx, blk.Hash())
	if err != nil || gen == nil {
		t.Fatalf("read stored genesis: %v", err)
	}
	return params.NormalizeConsensus(stored), gen
}

// TestProfile1StartRefusesConfigDigestMismatch: a node start accepts a
// stored Profile-1 chain whose genesis extraData is the configDigest of the
// stored config and refuses one whose extraData is empty (pre-AM39) or whose
// stored config differs (AM39 load-time refusal).
func TestProfile1StartRefusesConfigDigestMismatch(t *testing.T) {
	cfg, gen := am39StoreAndLoad(t, "genesis-mxa1-am39.json", nil)
	if err := cfg.ValidateProfile1(); err != nil {
		t.Fatalf("stored config refused by P4: %v", err)
	}
	if err := checkProfile1GenesisDigest(cfg, gen); err != nil {
		t.Fatalf("AM39 genesis refused at start: %v", err)
	}

	cfg, gen = am39StoreAndLoad(t, "genesis-mxa1.json", nil)
	if err := checkProfile1GenesisDigest(cfg, gen); err == nil || !strings.Contains(err.Error(), "got 0 bytes") {
		t.Fatalf("pre-AM39 genesis (empty extraData): error %v, want refusal", err)
	}

	cfg, gen = am39StoreAndLoad(t, "genesis-mxa1-am39.json", func(c *params.ChainConfig) { c.HotStuff.EpochLength = 20 })
	if err := checkProfile1GenesisDigest(cfg, gen); err == nil || !strings.Contains(err.Error(), "is not the configDigest") {
		t.Fatalf("stored config with another epochLength: error %v, want refusal", err)
	}

	cfg, gen = am39StoreAndLoad(t, "genesis-mxa1-am39.json", func(c *params.ChainConfig) { c.OsakaTime = nil })
	if err := checkProfile1GenesisDigest(cfg, gen); err == nil || !strings.Contains(err.Error(), "refused: missing osakaTime") {
		t.Fatalf("stored config without osakaTime: error %v, want refusal", err)
	}

	// Other chains are not checked.
	if err := checkProfile1GenesisDigest(&params.ChainConfig{}, nil); err != nil {
		t.Fatalf("non-profile chain checked: %v", err)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// v14StartCheck is the profile gate New runs on the stored chain config and
// genesis block on every start (node.go, "A chain that names an N42 profile
// is re-checked against it on every start").
func v14StartCheck(cfg *params.ChainConfig, gen block.IBlock) error {
	if cfg != nil && cfg.N42Profile != 0 {
		if err := cfg.ValidateProfile1(); err != nil {
			return err
		}
		return checkProfile1GenesisDigest(cfg, gen)
	}
	return nil
}

// v14StoreGenesis writes the mxa1-am39 genesis as init does, after mutate
// edits it (bypassing the JSON parse that would refuse the edit), and reads
// back the stored config and genesis block a start reads.
func v14StoreGenesis(t *testing.T, mutate func(*conf.Genesis)) (*params.ChainConfig, block.IBlock) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(am39NodeDir, "genesis-mxa1-am39.json"))
	if err != nil {
		t.Fatal(err)
	}
	g := new(conf.Genesis)
	if err := json.Unmarshal(raw, g); err != nil {
		t.Fatal(err)
	}
	g.Config = params.NormalizeConsensus(g.Config)
	params.ApplyStateCommitmentPreset(g.Config, params.StateCommitmentPresetQMDB)
	mutate(g)
	tx := memdb.BeginRw(t, memdb.NewTestDB(t))
	blk, err := WriteGenesisBlock(tx, g)
	if err != nil {
		t.Fatal(err)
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

// TestV14Profile2RefusedAtStart: the v1.4 draft (V14-2) requires a v1.3
// binary to refuse a Profile-2 chain at start. A stored chain whose config
// says n42Profile 2, with extraData the version-2 configDigest of that
// config, is refused; so is a Profile-1 chain whose extraData is the
// version-2 digest of its own config. The unmodified chain starts.
func TestV14Profile2RefusedAtStart(t *testing.T) {
	cfg, gen := v14StoreGenesis(t, func(*conf.Genesis) {})
	if err := v14StartCheck(cfg, gen); err != nil {
		t.Fatalf("profile-1 mxa1-am39 refused at start: %v", err)
	}

	v2Digest := func(c *params.ChainConfig) []byte {
		_, enc, err := c.Profile1ConfigDigest()
		if err != nil {
			t.Fatal(err)
		}
		enc = append([]byte(nil), enc...)
		enc[8] = 2 // version byte after "N42P1CFG"
		return crypto.Keccak256(enc)
	}

	cfg, gen = v14StoreGenesis(t, func(g *conf.Genesis) {
		g.Config.N42Profile = 2
		g.ExtraData = v2Digest(g.Config)
	})
	if cfg.N42Profile != 2 {
		t.Fatalf("stored n42Profile %d, want 2", cfg.N42Profile)
	}
	err := v14StartCheck(cfg, gen)
	if err == nil || !strings.Contains(err.Error(), "n42Profile 2 is not implemented") {
		t.Fatalf("profile-2 chain at start: error %v, want refusal", err)
	}
	// Only ValidateProfile1 catches it: the digest check alone is gated on
	// IsProfile1 and passes a profile-2 config.
	if err := checkProfile1GenesisDigest(cfg, gen); err != nil {
		t.Errorf("note changed: checkProfile1GenesisDigest now refuses profile 2 itself: %v", err)
	}

	cfg, gen = v14StoreGenesis(t, func(g *conf.Genesis) { g.ExtraData = v2Digest(g.Config) })
	err = v14StartCheck(cfg, gen)
	if err == nil || !strings.Contains(err.Error(), "is not the configDigest") {
		t.Fatalf("profile-1 chain with a v2 digest at start: error %v, want refusal", err)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// vectorSetsEnv names the directory that holds the shared vector sets for the
// import of a bundle. They are not part of the repository.
const vectorSetsEnv = "N42_BUNDLE_VECTORS"

// Every case of the shared vector sets goes through the real import, with its
// genesis, into an empty database, and comes out as its set says. A refused
// one leaves the database without a chain.
func TestBundleVectorSets(t *testing.T) {
	root := os.Getenv(vectorSetsEnv)
	if root == "" {
		t.Skipf("%s is not set", vectorSetsEnv)
	}
	for _, set := range []struct {
		name  string
		cases int
	}{
		{"vectors-import-append-position-1", 11},
		{"vectors-import-fields-1", 18},
		{"vectors-import-bundle-2-1", 52},
	} {
		t.Run(set.name, func(t *testing.T) { runBundleVectorSet(t, filepath.Join(root, set.name), set.cases) })
	}
}

func runBundleVectorSet(t *testing.T, dir string, want int) {
	type genesisFile struct {
		File string `json:"file"`
	}
	var set struct {
		Genesis genesisFile `json:"genesis"`
		Cases   []struct {
			Name     string       `json:"name"`
			Expected string       `json:"expected"`
			Reason   string       `json:"reason"`
			Genesis  *genesisFile `json:"genesis"`
		} `json:"cases"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		t.Fatal(err)
	}
	if len(set.Cases) != want {
		t.Fatalf("%d cases, want %d", len(set.Cases), want)
	}
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	for _, c := range set.Cases {
		t.Run(c.Name, func(t *testing.T) {
			file := set.Genesis
			if c.Genesis != nil {
				file = *c.Genesis
			}
			raw, err := os.ReadFile(filepath.Join(dir, file.File))
			if err != nil {
				t.Fatal(err)
			}
			g := new(conf.Genesis)
			if err := json.Unmarshal(raw, g); err != nil {
				t.Fatalf("%s does not decode", file.File)
			}
			db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
			err = db.Update(context.Background(), func(tx kv.RwTx) error {
				genesis, _, err := (&GenesisBlock{GenesisConfig: g}).Write(tx)
				if err != nil {
					t.Fatal(err)
				}
				if err := rawdb.WriteChainConfig(tx, genesis.Hash(), g.Config); err != nil {
					t.Fatal(err)
				}
				_, err = snapshotjoin.Import(tx, g.Config, genesis.Hash(), filepath.Join(dir, c.Name), nil)
				return err
			})
			switch {
			case c.Expected == "accept" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.Expected == "refuse" && err == nil:
				t.Fatalf("taken; it is to be refused: %s", c.Reason)
			case c.Expected != "accept" && c.Expected != "refuse":
				t.Fatalf("expected is %q", c.Expected)
			case err == nil:
				return
			}
			t.Logf("refused: %v", err)
			if err := db.View(context.Background(), func(tx kv.Tx) error {
				if h, err := rawdb.ReadCanonicalHash(tx, 0); err != nil || h != ([32]byte{}) {
					t.Errorf("a refused import left block 0 %x (%v)", h, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

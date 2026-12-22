// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/kv"
)

// noSyncProfile1Datadir writes the Profile-1 test genesis into a persistent
// datadir as init does, and returns the start configuration for it.
func noSyncProfile1Datadir(t *testing.T) *conf.Config {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(am39NodeDir, "genesis-mxa1-am39.json"))
	if err != nil {
		t.Fatal(err)
	}
	g := new(conf.Genesis)
	if err := json.Unmarshal(raw, g); err != nil {
		t.Fatal(err)
	}
	cfg := nodeTMinimalConfig(t.TempDir())
	cfg.NodeCfg.Profile = "n42"
	db, err := OpenDatabase(context.Background(), cfg, nil, kv.ChainDB.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		blk, err := WriteGenesisBlock(tx, g)
		if err != nil {
			return err
		}
		return WriteChainConfig(tx, blk.Hash(), g)
	}); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A real start of a stored Profile-1 chain with NO_SYNC=true in the process
// environment is refused in NewNode, before the consensus engine exists.
func TestNewNodeProfile1RefusesNoSync(t *testing.T) {
	cfg := noSyncProfile1Datadir(t)
	t.Setenv("NO_SYNC", "true")
	n, err := NewNode(nodeTNewContext(), cfg)
	if err == nil {
		n.Close()
		t.Fatal("Profile-1 node built with NO_SYNC=true")
	}
	if !strings.Contains(err.Error(), "unset: NO_SYNC (opens every MDBX database without fsync") {
		t.Fatalf("refused for another reason: %v", err)
	}
}

// NO_SYNC=false does not stop a Profile-1 node.
func TestNewNodeProfile1AllowsNoSyncFalse(t *testing.T) {
	cfg := noSyncProfile1Datadir(t)
	t.Setenv("NO_SYNC", "false")
	n, err := NewNode(nodeTNewContext(), cfg)
	if err != nil {
		t.Fatalf("Profile-1 node with NO_SYNC=false: %v", err)
	}
	n.Close()
}

// Other chains keep the switch: it is a bench tool there.
func TestNewNodeOtherChainAllowsNoSync(t *testing.T) {
	cfg := nodeTMinimalConfig(t.TempDir())
	t.Setenv("NO_SYNC", "true")
	n, err := NewNode(nodeTNewContext(), cfg)
	if err != nil {
		t.Fatalf("non-Profile-1 node with NO_SYNC=true: %v", err)
	}
	n.Close()
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// freezeAccountTable writes the marker a run with
// N42_STATE_WRITE_QMDB_ONLY=1 leaves in the datadir of cfg.
func freezeAccountTable(t *testing.T, cfg *conf.Config, marker []byte) {
	t.Helper()
	db, err := OpenDatabase(context.Background(), cfg, nil, kv.ChainDB.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Put(modules.QMDBMeta, commitment.QMDBAccountFrozenAtKey, marker)
	}); err != nil {
		t.Fatal(err)
	}
}

// A frozen Profile-1 datadir is refused with and without the QMDB variables,
// and the text never sends the operator to unsetting them.
func TestNewNodeProfile1RefusesFrozenAccountTable(t *testing.T) {
	cfg := noSyncProfile1Datadir(t)
	freezeAccountTable(t, cfg, binary.BigEndian.AppendUint64(nil, 1234))
	refused := func(name string) {
		n, err := NewNode(nodeTNewContext(), cfg)
		if err == nil {
			n.Close()
			t.Fatalf("%s: frozen Profile-1 datadir started", name)
		}
		for _, want := range []string{"frozen since block 1234", "accountFrozenAt", "no environment setting", "rebuild it"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: message lacks %q: %v", name, want, err)
			}
		}
		if strings.Contains(err.Error(), "unset") {
			t.Fatalf("%s: message suggests unsetting: %v", name, err)
		}
	}
	refused("clean environment")
	t.Setenv("N42_STATE_WRITE_QMDB_ONLY", "1")
	t.Setenv("N42_STATE_READ_QMDB", "1")
	refused("both variables set")
}

// A marker of unexpected length is still a marker.
func TestNewNodeProfile1RefusesOddFrozenMarker(t *testing.T) {
	cfg := noSyncProfile1Datadir(t)
	freezeAccountTable(t, cfg, []byte{1})
	n, err := NewNode(nodeTNewContext(), cfg)
	if err == nil {
		n.Close()
		t.Fatal("started")
	}
	if !strings.Contains(err.Error(), "frozen since an unknown block") {
		t.Fatalf("message: %v", err)
	}
}

// On an unfrozen Profile-1 datadir the variables themselves are refused, and
// the text says what a frozen one would need. The clean start of such a
// datadir is TestNewNodeProfile1AllowsNoSyncFalse.
func TestNewNodeProfile1RefusesQMDBStateModes(t *testing.T) {
	for _, name := range []string{"N42_STATE_WRITE_QMDB_ONLY", "N42_STATE_READ_QMDB"} {
		t.Run(name, func(t *testing.T) {
			cfg := noSyncProfile1Datadir(t)
			t.Setenv(name, "1")
			n, err := NewNode(nodeTNewContext(), cfg)
			if err == nil {
				n.Close()
				t.Fatal("started")
			}
			if !strings.Contains(err.Error(), name+" (") || !strings.Contains(err.Error(), "must be rebuilt") {
				t.Fatalf("message: %v", err)
			}
		})
	}
}

// Other chains keep starting on a frozen datadir: the qs fleet runs on one.
func TestNewNodeOtherChainAllowsFrozenAccountTable(t *testing.T) {
	cfg := nodeTMinimalConfig(t.TempDir())
	freezeAccountTable(t, cfg, binary.BigEndian.AppendUint64(nil, 1234))
	n, err := NewNode(nodeTNewContext(), cfg)
	if err != nil {
		t.Fatalf("non-Profile-1 datadir refused: %v", err)
	}
	n.Close()
}

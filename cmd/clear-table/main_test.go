package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/internal/offlineguard/guardtest"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
)

func TestCheckClear(t *testing.T) {
	p1 := filepath.Join(t.TempDir(), "chaindata")
	guardtest.MakeDatadir(t, p1, 1, false)
	old := filepath.Join(t.TempDir(), "chaindata")
	guardtest.MakeDatadir(t, old, 0, true)

	if err := checkClear(p1, "Account", true); err == nil {
		t.Fatal("P1 datadir not refused")
	}
	if err := checkClear(old, "Account", false); err != nil {
		t.Fatalf("plain table on non-P1 refused: %v", err)
	}
	for _, tbl := range []string{modules.HotStuffState, "CommitmentBranches", modules.QMDBMeta} {
		if err := checkClear(old, tbl, false); err == nil {
			t.Fatalf("%s cleared without flag", tbl)
		}
		if err := checkClear(old, tbl, true); err != nil {
			t.Fatalf("%s with flag refused: %v", tbl, err)
		}
	}

	// A refused check leaves the datadir unchanged.
	db, err := mdbx.NewMDBX(log.New()).Path(old).Label(kv.ChainDB).PageSize(4096).
		MapSize(1 * datasize.GB).Accede().Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_ = checkClear(old, modules.HotStuffState, false)
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		if has, _ := tx.Has(modules.HotStuffState, []byte("state")); !has {
			t.Fatal("journal vanished")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

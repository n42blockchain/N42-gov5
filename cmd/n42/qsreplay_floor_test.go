package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/offlineguard/guardtest"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func openFloorDB(t *testing.T, dir string) kv.RwDB {
	t.Helper()
	guardtest.UseChaindataTables(t)
	db, err := mdbx.NewMDBX(log.New()).Path(dir).Label(kv.ChainDB).PageSize(4096).
		MapSize(1 * datasize.GB).Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func committed(t *testing.T, db kv.RwDB) types.Hash {
	t.Helper()
	var h types.Hash
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		h = rawdb.ReadHotStuffCommittedHead(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestWithPinnedFloorRestores(t *testing.T) {
	datadir := t.TempDir()
	db := openFloorDB(t, filepath.Join(datadir, "chaindata"))
	orig, floor := types.Hash{0xaa}, types.Hash{0xbb}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteHotStuffCommittedHead(tx, orig)
	}); err != nil {
		t.Fatal(err)
	}

	// Success path: pinned inside, restored after, marker gone.
	err := withPinnedFloor(context.Background(), db, datadir, floor, func(context.Context) error {
		if got := committed(t, db); got != floor {
			t.Fatalf("not pinned: %x", got)
		}
		if _, err := os.Stat(qsReplayMarkerPath(datadir)); err != nil {
			t.Fatalf("marker missing during run: %v", err)
		}
		return nil
	})
	if err != nil || committed(t, db) != orig {
		t.Fatalf("success path: err=%v head=%x", err, committed(t, db))
	}
	if _, err := os.Stat(qsReplayMarkerPath(datadir)); !os.IsNotExist(err) {
		t.Fatal("marker left behind")
	}

	// Injected failure restores too and returns the error.
	boom := errors.New("injected")
	err = withPinnedFloor(context.Background(), db, datadir, floor, func(context.Context) error { return boom })
	if !errors.Is(err, boom) || committed(t, db) != orig {
		t.Fatalf("failure path: err=%v head=%x", err, committed(t, db))
	}

	// A panic restores as well.
	func() {
		defer func() { _ = recover() }()
		_ = withPinnedFloor(context.Background(), db, datadir, floor, func(context.Context) error { panic("x") })
	}()
	if committed(t, db) != orig {
		t.Fatal("panic path did not restore")
	}
}

func TestRecoverQsReplayMarker(t *testing.T) {
	datadir := t.TempDir()
	db := openFloorDB(t, filepath.Join(datadir, "chaindata"))
	orig, floor := types.Hash{0xaa}, types.Hash{0xbb}
	// Simulate a SIGKILLed run: marker written, floor pinned, no cleanup.
	if err := writeQsReplayMarker(qsReplayMarkerPath(datadir), orig); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteHotStuffCommittedHead(tx, floor)
	}); err != nil {
		t.Fatal(err)
	}
	if err := recoverQsReplayMarker(context.Background(), db, datadir); err != nil {
		t.Fatal(err)
	}
	if committed(t, db) != orig {
		t.Fatalf("not recovered: %x", committed(t, db))
	}
	if _, err := os.Stat(qsReplayMarkerPath(datadir)); !os.IsNotExist(err) {
		t.Fatal("marker not removed")
	}
	if err := recoverQsReplayMarker(context.Background(), db, datadir); err != nil {
		t.Fatalf("no-marker recovery: %v", err)
	}
}

func TestQsReplayRefuse(t *testing.T) {
	mk := func(profile uint64, journal bool) string {
		d := t.TempDir()
		guardtest.MakeDatadir(t, filepath.Join(d, "chaindata"), profile, journal)
		return d
	}
	if err := qsReplayRefuse(mk(1, true)); err == nil {
		t.Fatal("Profile-1 validator not refused")
	}
	// The tool writes the committed-head marker without a QC: refused on
	// every Profile-1 datadir, a follower's too (committed-head rule,
	// condition 8).
	if err := qsReplayRefuse(mk(1, false)); err == nil {
		t.Fatal("Profile-1 follower not refused")
	}
	if err := qsReplayRefuse(mk(0, true)); err != nil {
		t.Fatalf("non-Profile-1 refused: %v", err)
	}
}

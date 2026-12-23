// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package changeset

import (
	"context"
	"testing"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
)

// A store made before the pack table existed, opened without creating it, is a
// store of single rows: it is read and written as before.
func TestStoreWithoutPackTableIsNotPacked(t *testing.T) {
	defer SetPackedForTest(false)() // it is about single rows
	n42Tables(t)
	ctx := context.Background()
	old := kv.TableCfg{}
	for name, item := range kv.ChaindataTablesCfg {
		if name != modules.AccountChangePacks {
			old[name] = item
		}
	}
	dir := t.TempDir()
	db, err := mdbx.NewMDBX(log.New()).Path(dir).MapSize(512 * datasize.MB).WithTableCfg(func(kv.TableCfg) kv.TableCfg { return old }).Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx kv.RwTx) error { return writeAccounts(tx, 3, packedFixture(t)[3]) }); err != nil {
		t.Fatal(err)
	}
	// Rewritten values leave rows in the free list, which handle 0 reads.
	for i := range 3 {
		if err := db.Update(ctx, func(tx kv.RwTx) error {
			return tx.Put(modules.DatabaseInfo, []byte("x"), make([]byte, 100_000*(i+1)))
		}); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	for _, readonly := range []bool{true, false} {
		o := mdbx.NewMDBX(log.New()).Path(dir).MapSize(512 * datasize.MB).Accede()
		if readonly {
			o = o.Readonly()
		}
		db, err := o.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx kv.Tx) error {
			if err := RefusePackedStore(tx); err != nil {
				t.Errorf("readonly %v: %v", readonly, err)
			}
			if err := CheckPackedForm(tx); err != nil {
				t.Errorf("readonly %v: %v", readonly, err)
			}
			return ForRange(tx, modules.AccountChangeSet, 100, 200, func(uint64, []byte, []byte) error { return nil })
		}); err != nil {
			t.Errorf("readonly %v: %v", readonly, err)
		}
		if !readonly {
			if err := db.Update(ctx, func(tx kv.RwTx) error { return writeAccounts(tx, 4, packedFixture(t)[3]) }); err != nil {
				t.Errorf("write: %v", err)
			}
		}
		db.Close()
	}
}

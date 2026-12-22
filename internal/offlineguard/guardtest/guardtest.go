// Package guardtest builds small MDBX datadirs for offline-tool tests.
package guardtest

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// UseChaindataTables points the global chaindata table config at the full
// N42 table set for the duration of the test.
func UseChaindataTables(t testing.TB) {
	t.Helper()
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
}

// MakeDatadir builds a small chaindata MDBX env at dir (the caller owns dir,
// typically under t.TempDir()) holding a genesis config with the given
// n42Profile and, when journal is set, a HotStuffState "state" record.
func MakeDatadir(t testing.TB, dir string, profile uint64, journal bool) {
	t.Helper()
	UseChaindataTables(t)
	db, err := mdbx.NewMDBX(log.New()).Path(dir).Label(kv.ChainDB).
		PageSize(4096).MapSize(1 * datasize.GB).Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	genesis := types.Hash{1}
	raw, _ := json.Marshal(&params.ChainConfig{N42Profile: profile})
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := rawdb.WriteCanonicalHash(tx, genesis, 0); err != nil {
			return err
		}
		if err := tx.Put(modules.ChainConfig, modules.ConfigKey(genesis), raw); err != nil {
			return err
		}
		if journal {
			return tx.Put(modules.HotStuffState, []byte("state"), []byte{1})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

package commitment

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

var errQMDBDisk = errors.New("input/output error")

// brokenIndexTx fails one operation on the index table.
type brokenIndexTx struct {
	kv.RwTx
	op string
}

func (t brokenIndexTx) Put(table string, k, v []byte) error {
	if t.op == "put" && table == modules.QMDBIndex {
		return errQMDBDisk
	}
	return t.RwTx.Put(table, k, v)
}

func (t brokenIndexTx) Delete(table string, k []byte) error {
	if t.op == "delete" && table == modules.QMDBIndex {
		return errQMDBDisk
	}
	return t.RwTx.Delete(table, k)
}

func (t brokenIndexTx) GetOne(table string, k []byte) ([]byte, error) {
	if t.op == "get" && table == modules.QMDBIndex {
		return nil, errQMDBDisk
	}
	return t.RwTx.GetOne(table, k)
}

// TestQMDBFlushReturnsIndexErrors: a failed write, delete or read of the index
// makes the flush of the batch fail, and that of any later one.
func TestQMDBFlushReturnsIndexErrors(t *testing.T) {
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })
	live, gone := types.Address{1}, types.Address{2}
	acct := func(nonce uint64) *account.StateAccount {
		return &account.StateAccount{Initialised: true, Nonce: nonce}
	}

	for _, op := range []string{"", "put", "delete", "get"} {
		t.Run("fail "+op, func(t *testing.T) {
			tx, err := memdb.NewTestDB(t).BeginRw(context.Background())
			require.NoError(t, err)
			defer tx.Rollback()
			r := NewQMDBRootComputer()
			r.UseMDBXIndex(tx)
			_, err = r.ComputeRoot(map[types.Address]*account.StateAccount{live: acct(1), gone: acct(1)}, nil)
			require.NoError(t, err)
			_, err = r.FlushTo(tx)
			require.NoError(t, err)
			r.CommitFlushed()

			r.SetIndexTx(brokenIndexTx{tx, op})
			_, err = r.ComputeRoot(map[types.Address]*account.StateAccount{live: acct(2), gone: nil}, nil)
			require.NoError(t, err)
			r.SetIndexTx(tx)
			for range 2 {
				_, err = r.FlushTo(tx)
				if op == "" {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, errQMDBDisk)
				}
			}
		})
	}
}

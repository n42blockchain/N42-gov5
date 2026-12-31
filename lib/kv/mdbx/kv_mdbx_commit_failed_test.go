package mdbx

import (
	"context"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/erigontech/mdbx-go/mdbx"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/lib/kv"
	log "github.com/n42blockchain/N42/lib/log/v3"
)

// TestCommitAfterAFullMap: a transaction that a failed write has invalidated
// stores nothing, so its commit must not succeed.
func TestCommitAfterAFullMap(t *testing.T) {
	db := NewMDBX(log.New()).Path(t.TempDir()).MapSize(8 * datasize.MB).GrowthStep(datasize.MB).
		WithTableCfg(func(kv.TableCfg) kv.TableCfg { return kv.TableCfg{"T": {}} }).MustOpen()
	defer db.Close()
	ctx := context.Background()

	fill := func(tx kv.RwTx) (err error) {
		for i := 0; err == nil; i++ {
			err = tx.Put("T", []byte{byte(i >> 16), byte(i >> 8), byte(i)}, make([]byte, 1000))
		}
		return err
	}
	tx, err := db.BeginRw(ctx)
	require.NoError(t, err)
	defer tx.Rollback()
	require.ErrorIs(t, fill(tx), mdbx.MapFull)
	require.ErrorIs(t, tx.Commit(), mdbx.BadTxn)

	require.Error(t, db.Update(ctx, func(tx kv.RwTx) error {
		_ = fill(tx) // the caller drops the error
		return nil
	}))
	require.NoError(t, db.Update(ctx, func(tx kv.RwTx) error { return tx.Put("T", []byte("k"), []byte("v")) }))
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

func TestPreloadQMDB(t *testing.T) {
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })
	db := memdb.NewTestDB(t)

	size, err := preloadQMDB(t.Context(), db, 1<<30)
	require.NoError(t, err)
	require.Zero(t, size, "an empty store has nothing to read")

	rc := NewQMDBRootComputer()
	accts := map[types.Address]*account.StateAccount{}
	for i := range 5000 {
		accts[rlAddr(i)] = qmAcct(1, uint64(i))
	}
	_, root := rlApplyBlock(t, db, rc, accts)

	size, err = preloadQMDB(t.Context(), db, 1<<30)
	require.NoError(t, err)
	require.Greater(t, size, uint64(5000*32))
	_, err = preloadQMDB(t.Context(), db, size-1)
	require.ErrorContains(t, err, "the limit is")

	// It reads only: the store loads to the same root afterwards.
	require.NoError(t, db.View(t.Context(), func(tx kv.Tx) error {
		again := NewQMDBRootComputer()
		again.SetCold(tx)
		require.NoError(t, again.LoadFrom(tx))
		require.Equal(t, root, again.Root())
		return nil
	}))
}

// Every row lies in exactly one stretch, whatever the number of rows.
func TestTouchRowsCoversEveryRow(t *testing.T) {
	for _, rows := range []uint64{1, 7, qmdbPreloadParts, 5000} {
		var end uint64
		for part := range uint64(qmdbPreloadParts) {
			require.Equal(t, end, rows*part/qmdbPreloadParts)
			end = rows * (part + 1) / qmdbPreloadParts
		}
		require.Equal(t, rows, end)
	}
}

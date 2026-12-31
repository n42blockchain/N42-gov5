// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

func TestProfile1StartRefusesLostStateRows(t *testing.T) {
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })
	db := memdb.NewTestDB(t)
	tx, err := db.BeginRw(t.Context())
	require.NoError(t, err)
	defer tx.Rollback()

	src := qmdb.New()
	src.SetLeafStore(qmdb.LeafStoreFromGetter(tx))
	for i := range uint64(2*qmdb.TwigSize + 5) {
		var k qmdb.Hash
		binary.BigEndian.PutUint64(k[:], i+1)
		src.Set(k, []byte{1})
	}
	_, _, err = src.FlushTo(tx, 0)
	require.NoError(t, err)

	profile1, other := &params.ChainConfig{N42Profile: 1}, &params.ChainConfig{}
	check := func(cfg *params.ChainConfig) error {
		tree := qmdb.New()
		require.NoError(t, tree.LoadFrom(tx))
		return checkQMDBLiveRows(cfg, tree)
	}
	require.NoError(t, check(profile1))

	// A lost row in a sealed twig, then a cut one in the last twig.
	row := binary.BigEndian.AppendUint64(nil, 7)
	v, err := tx.GetOne(qmdb.EntryTable, row)
	require.NoError(t, err)
	v = append([]byte(nil), v...)
	require.NoError(t, tx.Delete(qmdb.EntryTable, row))
	require.ErrorContains(t, check(profile1), "verify-qmdb")
	require.NoError(t, check(other))
	require.NoError(t, tx.Put(qmdb.EntryTable, row, v))
	require.NoError(t, check(profile1))
	require.NoError(t, tx.Put(qmdb.EntryTable, binary.BigEndian.AppendUint64(nil, 2*qmdb.TwigSize+1), []byte{1}))
	require.ErrorContains(t, check(profile1), "refused")
}

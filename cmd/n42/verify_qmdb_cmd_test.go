// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

func TestVerifyQMDBCommand(t *testing.T) {
	dir := t.TempDir()
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })
	update := func(f func(tx kv.RwTx) error) {
		t.Helper()
		db, err := mdbx.NewMDBX(log2.New()).Path(filepath.Join(dir, "chaindata")).Label(kv.ChainDB).GrowthStep(16 * datasize.MB).Open(t.Context())
		require.NoError(t, err)
		defer db.Close()
		require.NoError(t, db.Update(t.Context(), f))
	}
	file := filepath.Join(dir, "chaindata", "mdbx.dat")
	run := func(word string, good bool) {
		t.Helper()
		before, err := os.ReadFile(file)
		require.NoError(t, err)
		out, err := runNode(t, "db", "verify-qmdb", "--data.dir", dir)
		require.Equal(t, good, err == nil, out)
		require.Contains(t, out, word)
		after, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, sha256.Sum256(before), sha256.Sum256(after), "the check wrote to the database")
	}

	update(func(tx kv.RwTx) error { return nil })
	run("no QMDB state", false)

	accts := map[types.Address]*account.StateAccount{}
	for i := range 5000 {
		a := &account.StateAccount{Initialised: true, Nonce: 1}
		a.Balance.SetUint64(uint64(i))
		accts[types.BytesToAddress(binary.BigEndian.AppendUint32(nil, uint32(i+1)))] = a
	}
	update(func(tx kv.RwTx) error {
		rc := commitment.NewQMDBRootComputer()
		rc.SetCold(tx)
		if _, err := rc.ComputeRoot(accts, nil); err != nil {
			return err
		}
		if _, err := rc.FlushTo(tx); err != nil {
			return err
		}
		return rawdb.WriteQMDBApplied(tx, 7, [32]byte{1})
	})
	run("OK block 7", true)

	lock := flock.New(filepath.Join(dir, "LOCK"))
	ok, err := lock.TryLock()
	require.True(t, ok && err == nil)
	run("already used by another process", false)
	require.NoError(t, lock.Unlock())
	run("5000 live entries", true)

	// One damaged byte each time: an entry, a leaf blob, a twig record.
	flip := func(table string, row uint64, at int) {
		update(func(tx kv.RwTx) error {
			k := binary.BigEndian.AppendUint64(nil, row)
			v, err := tx.GetOne(table, k)
			if err != nil {
				return err
			}
			v = append([]byte(nil), v...)
			v[at] ^= 1
			return tx.Put(table, k, v)
		})
	}
	for _, d := range []struct {
		table string
		row   uint64
		at    int
		word  string
	}{
		{qmdb.EntryTable, 3000, 34, "slot 3000"},
		{qmdb.EntryTable, 3000, 2, "slot 3000"},
		{qmdb.LeavesTable, 1, 400, "twig 1 "},
		{qmdb.TwigTable, 1, 40, "twig 1 "},
	} {
		flip(d.table, d.row, d.at)
		run(d.word, false)
		flip(d.table, d.row, d.at)
	}
	run("OK block 7", true)
}

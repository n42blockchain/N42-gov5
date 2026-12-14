// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// A fixture with one empty account with storage, one without, a retained
// empty account (tree only) and a normal account with storage.
func TestExportCountsEmptyAccounts(t *testing.T) {
	st := pqBase()
	// The contract would need its bytecode in the Code table; keep the EOA.
	delete(st.accounts, pqContract)
	delete(st.storage, pqContract)
	st.storage[pqEOA] = map[types.Hash]*uint256.Int{pqSlot2: uint256.NewInt(9)}
	emptyWith, emptyWithout := types.HexToAddress("0xe1"), types.HexToAddress("0xe2")
	for _, a := range []types.Address{emptyWith, emptyWithout} {
		e := account.NewAccount()
		e.Initialised = true
		st.accounts[a] = &e
	}
	st.storage[emptyWith] = map[types.Hash]*uint256.Int{pqSlot1: uint256.NewInt(5)}
	treeState := pqState{accounts: map[types.Address]*account.StateAccount{}, storage: st.storage}
	for a, v := range st.accounts {
		treeState.accounts[a] = v
	}
	retained := account.NewAccount()
	retained.Initialised = true
	treeState.accounts[types.HexToAddress("0xe3")] = &retained

	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	db := memdb.NewTestDB(t)
	var counts EmptyCounts
	var out bytes.Buffer
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		for addr, a := range st.accounts {
			enc := make([]byte, a.EncodingLengthForStorage())
			a.EncodeForStorage(enc)
			if err := tx.Put(modules.Account, addr[:], enc); err != nil {
				return err
			}
		}
		for addr, slots := range st.storage {
			for slot, v := range slots {
				if err := tx.Put(modules.Storage, modules.PlainGenerateCompositeStorageKey(addr[:], slot[:]), v.Bytes()); err != nil {
					return err
				}
			}
		}
		rc := commitment.NewQMDBRootComputer()
		if _, err := rc.ComputeRoot(treeState.accounts, treeState.storage); err != nil {
			return err
		}
		if _, err := rc.FlushTo(tx); err != nil {
			return err
		}
		accounts, _, err := ExportAccountsCounted(tx, rc.Tree(), json.NewEncoder(&out), 0, log.New(), time.Now(), &counts)
		if err != nil {
			return err
		}
		require.Equal(t, uint64(3), accounts)
		return nil
	}))
	require.Equal(t, uint64(2), counts.Accounts)
	require.Equal(t, uint64(1), counts.AccountsWithStorage)
	require.Equal(t, uint64(1), counts.Retained)
	w := RetainedEmptyWarning(counts.Retained)
	require.Contains(t, w, "clients may compute different roots when one is touched")
	require.Empty(t, RetainedEmptyWarning(0))
}

func TestManifestEmptyFields(t *testing.T) {
	raw, err := json.Marshal(&Manifest{Accounts: 5, EmptyAccounts: 2, EmptyWithStorage: 1, RetainedEmpty: 3})
	require.NoError(t, err)
	for _, want := range []string{`"empty_accounts":2`, `"empty_accounts_with_storage":1`, `"retained_empty":3`} {
		require.True(t, strings.Contains(string(raw), want), want)
	}
	// A bundle.json from before the fields existed still loads.
	var old Manifest
	require.NoError(t, json.Unmarshal([]byte(`{"format":"x","accounts":7,"storage_slots":1,"qmdb_live_leaves":9}`), &old))
	require.Equal(t, uint64(7), old.Accounts)
	require.Zero(t, old.EmptyAccounts+old.EmptyWithStorage+old.RetainedEmpty)
}

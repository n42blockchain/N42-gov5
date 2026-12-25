// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
	// A third empty row (without storage) and two retained leaves make the
	// counters distinct: 3 / 1 / 2, so a swap of any two cannot cancel.
	e4 := account.NewAccount()
	e4.Initialised = true
	st.accounts[types.HexToAddress("0xe4")] = &e4
	treeState.accounts[types.HexToAddress("0xe4")] = &e4
	for _, a := range []types.Address{types.HexToAddress("0xe3"), types.HexToAddress("0xe5")} {
		r := account.NewAccount()
		r.Initialised = true
		treeState.accounts[a] = &r
	}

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
		require.Equal(t, uint64(4), accounts)
		return nil
	}))
	require.Equal(t, uint64(3), counts.Accounts)
	require.Equal(t, uint64(1), counts.AccountsWithStorage)
	require.Equal(t, uint64(2), counts.Retained)
	require.True(t, counts.Complete)
	require.ErrorContains(t, checkRetainedEmpty(counts.Retained), "2 empty-account leaves of the QMDB tree have no plain account row")
	require.NoError(t, checkRetainedEmpty(0))
}

func TestManifestEmptyFields(t *testing.T) {
	m := Manifest{Accounts: 5, EmptyCountsComplete: true, EmptyAccounts: 3, EmptyWithStorage: 1, RetainedEmpty: 2}
	raw, err := json.Marshal(&m)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	// Distinct values under their own names: a swap or a missing assignment
	// changes one of these.
	require.EqualValues(t, 3, fields["empty_accounts"])
	require.EqualValues(t, 1, fields["empty_accounts_with_storage"])
	require.EqualValues(t, 2, fields["retained_empty"])
	require.Equal(t, true, fields["empty_counts_complete"])
	var back Manifest
	require.NoError(t, json.Unmarshal(raw, &back))
	require.True(t, back.has("retained_empty"))
	back.present = nil // known of a manifest that was read only
	require.Equal(t, m, back)

	// Not counted: the counters are omitted, not written as zero, and a
	// reader does not take them.
	raw, err = json.Marshal(&Manifest{Accounts: 5, EmptyAccounts: 3})
	require.NoError(t, err)
	require.False(t, strings.Contains(string(raw), "empty_"), string(raw))
	require.NoError(t, json.Unmarshal([]byte(`{"accounts":7,"empty_accounts":3,"empty_accounts_with_storage":1,"retained_empty":2}`), &back))
	require.False(t, back.EmptyCountsComplete, "no flag: not counted")
	require.Zero(t, back.EmptyAccounts+back.EmptyWithStorage+back.RetainedEmpty)
	// A complete flag without a counter is refused.
	require.Error(t, json.Unmarshal([]byte(`{"empty_counts_complete":true,"empty_accounts":3}`), &back))
	// A bundle.json from before the fields existed still loads.
	var old Manifest
	require.NoError(t, json.Unmarshal([]byte(`{"format":"x","accounts":7,"storage_slots":1,"qmdb_live_leaves":9}`), &old))
	require.Equal(t, uint64(7), old.Accounts)
	require.False(t, old.EmptyCountsComplete)
}

// The export's wiring from the counter to bundle.json: distinct non-zero
// values, so a swapped or an unassigned counter shows.
func TestEmptyCountsWiring(t *testing.T) {
	var st StagedState
	st.setEmptyCounts(EmptyCounts{Accounts: 3, AccountsWithStorage: 1, Retained: 2, Complete: true})
	require.Equal(t, StagedState{EmptyCountsComplete: true, EmptyAccounts: 3, EmptyWithStorage: 1, RetainedEmpty: 2}, st)
	var m Manifest
	m.setEmptyCounts(&st)
	raw, err := json.Marshal(&m)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.EqualValues(t, 3, fields["empty_accounts"])
	require.EqualValues(t, 1, fields["empty_accounts_with_storage"])
	require.EqualValues(t, 2, fields["retained_empty"])
	require.Equal(t, true, fields["empty_counts_complete"])

	// An incomplete count reaches bundle.json as "not counted".
	st.setEmptyCounts(EmptyCounts{Accounts: 3})
	m.setEmptyCounts(&st)
	raw, err = json.Marshal(&m)
	require.NoError(t, err)
	require.False(t, strings.Contains(string(raw), "empty_"), string(raw))
}

// A stage an older exporter completed with retained empty leaves is not
// published either.
func TestFinishBundleRefusesRetainedStage(t *testing.T) {
	stage, dir := t.TempDir(), filepath.Join(t.TempDir(), "bundle")
	raw, err := json.Marshal(&StagedState{Format: ManifestFormat2, EmptyCountsComplete: true, RetainedEmpty: 2})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stage, FileStage), raw, 0o644))
	_, err = FinishBundle(context.Background(), nil, stage, dir, ExportOptions{})
	require.ErrorContains(t, err, "2 empty-account leaves of the QMDB tree have no plain account row")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

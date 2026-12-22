// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"context"
	"strings"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

var (
	pqContract = types.HexToAddress("0xc0")
	pqEOA      = types.HexToAddress("0xe0")
	pqSlot1    = types.HexToHash("0x01")
	pqSlot2    = types.HexToHash("0x02")
)

// pqState is a state as the root computer takes it.
type pqState struct {
	accounts map[types.Address]*account.StateAccount
	storage  map[types.Address]map[types.Hash]*uint256.Int
}

func pqBase() pqState {
	c := account.NewAccount()
	c.Initialised, c.Nonce, c.CodeHash = true, 1, types.HexToHash("0xc0de")
	e := account.NewAccount()
	e.Initialised, e.Nonce = true, 3
	e.Balance.SetUint64(1e18)
	return pqState{
		accounts: map[types.Address]*account.StateAccount{pqContract: &c, pqEOA: &e},
		storage: map[types.Address]map[types.Hash]*uint256.Int{
			pqContract: {pqSlot1: uint256.NewInt(0x11), pqSlot2: uint256.NewInt(0x22)},
		},
	}
}

// pqCheck writes plain as the plain tables and tree as a flushed QMDB tree in
// one database, and runs VerifyPlainQMDB on them.
func pqCheck(t *testing.T, plain, tree pqState) *PlainQMDBReport {
	t.Helper()
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	db := memdb.NewTestDB(t)
	var report *PlainQMDBReport
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		for addr, a := range plain.accounts {
			enc := make([]byte, a.EncodingLengthForStorage())
			a.EncodeForStorage(enc)
			if err := tx.Put(modules.Account, addr[:], enc); err != nil {
				return err
			}
		}
		for addr, slots := range plain.storage {
			for slot, v := range slots {
				if err := tx.Put(modules.Storage, modules.PlainGenerateCompositeStorageKey(addr[:], slot[:]), v.Bytes()); err != nil {
					return err
				}
			}
		}
		rc := commitment.NewQMDBRootComputer()
		if _, err := rc.ComputeRoot(tree.accounts, tree.storage); err != nil {
			return err
		}
		if _, err := rc.FlushTo(tx); err != nil {
			return err
		}
		var err error
		report, err = VerifyPlainQMDB(tx, rc.Tree(), 4)
		if err != nil {
			return err
		}
		// The persisted tree, reloaded, gives the same verdict.
		at, err := VerifyPlainQMDBAt(tx, 4)
		if err != nil {
			return err
		}
		require.Equal(t, report, at, "VerifyPlainQMDBAt on the persisted tree")
		return nil
	}))
	return report
}

func TestVerifyPlainQMDBMatch(t *testing.T) {
	r := pqCheck(t, pqBase(), pqBase())
	require.NoError(t, r.Err())
	require.Equal(t, uint64(2), r.Accounts)
	require.Equal(t, uint64(2), r.Slots)
	require.Equal(t, uint64(4), r.Matched)
	require.Equal(t, uint64(4), r.Live)
}

// The replay-v2 defect: a slot in plain state the tree never received.
func TestVerifyPlainQMDBPlainOnlySlot(t *testing.T) {
	tree := pqBase()
	delete(tree.storage[pqContract], pqSlot2)
	r := pqCheck(t, pqBase(), tree)
	require.False(t, r.OK())
	require.Equal(t, uint64(1), r.Missing)
	require.Zero(t, r.Differ)
	require.Zero(t, r.Extra)
	require.Error(t, r.Err())
	require.True(t, strings.Contains(r.Err().Error(), "in plain only"), r.Err().Error())
}

func TestVerifyPlainQMDBValueDiffers(t *testing.T) {
	tree := pqBase()
	tree.storage[pqContract][pqSlot1] = uint256.NewInt(0x12)
	tree.accounts[pqEOA].Balance.SetUint64(7)
	r := pqCheck(t, pqBase(), tree)
	require.False(t, r.OK())
	require.Equal(t, uint64(2), r.Differ)
	require.Zero(t, r.Missing)
	require.Zero(t, r.Extra)
	require.Error(t, r.Err())
}

func TestVerifyPlainQMDBQMDBOnlyKey(t *testing.T) {
	plain := pqBase()
	delete(plain.storage[pqContract], pqSlot2)
	r := pqCheck(t, plain, pqBase())
	require.False(t, r.OK())
	require.Zero(t, r.Missing)
	require.Zero(t, r.Differ)
	require.Equal(t, int64(1), r.Extra)
	require.Error(t, r.Err())

	// An account only the tree holds is caught the same way.
	plain = pqBase()
	delete(plain.accounts, pqEOA)
	r = pqCheck(t, plain, pqBase())
	require.Equal(t, int64(1), r.Extra)
	require.Error(t, r.Err())
}

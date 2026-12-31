package ethel

import (
	"errors"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

var errHashDisk = errors.New("input/output error")

// brokenHashTx fails one operation on HashedStorage.
type brokenHashTx struct {
	kv.RwTx
	op string
}

func (t brokenHashTx) fail(op, table string) error {
	if op == t.op && table == modules.HashedStorage {
		return errHashDisk
	}
	return nil
}

func (t brokenHashTx) Put(table string, k, v []byte) error {
	return errors.Join(t.fail("put", table), t.RwTx.Put(table, k, v))
}

func (t brokenHashTx) Delete(table string, k []byte) error {
	return errors.Join(t.fail("delete", table), t.RwTx.Delete(table, k))
}

func (t brokenHashTx) Cursor(table string) (kv.Cursor, error) {
	if err := t.fail("cursor", table); err != nil {
		return nil, err
	}
	return t.RwTx.Cursor(table)
}

func TestHashOnlyComputerReturnsStorageErrors(t *testing.T) {
	prev := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	tx := memdb.BeginRw(t, memdb.NewTestDB(t))
	addr, slot := types.Address{1}, types.Hash{2}
	set := func(v uint64) map[types.Address]map[types.Hash]*uint256.Int {
		return map[types.Address]map[types.Hash]*uint256.Int{addr: {slot: uint256.NewInt(v)}}
	}
	run := func(op string, accounts map[types.Address]*account.StateAccount, storage map[types.Address]map[types.Hash]*uint256.Int) error {
		_, err := NewHashOnlyComputer(brokenHashTx{tx, op}).ComputeRoot(accounts, storage)
		return err
	}
	require.NoError(t, run("", nil, set(1)))
	require.ErrorIs(t, run("put", nil, set(2)), errHashDisk)
	require.ErrorIs(t, run("delete", nil, set(0)), errHashDisk)
	require.NoError(t, run("", nil, set(1)))
	gone := map[types.Address]*account.StateAccount{addr: nil}
	require.ErrorIs(t, run("cursor", gone, nil), errHashDisk)
	require.ErrorIs(t, run("delete", gone, nil), errHashDisk)
}

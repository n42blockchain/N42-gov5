// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

const (
	isAddr1 = "0x1100000000000000000000000000000000000000"
	isAddr2 = "0x2200000000000000000000000000000000000000"
	isSlotA = "0x00000000000000000000000000000000000000000000000000000000000000ab"
	isSlotB = "0x0000000000000000000000000000000000000000000000000000000000000002"
	isValue = "0x0000000000000000000000000000000000000000000000000000000000000007"
)

// importStateTree holds account 1 (nonce 1) with slots A and B, and account 2.
func importStateTree() *qmdb.Tree {
	tree := qmdb.New()
	a := account.NewAccount()
	a.Nonce = 1
	leaf := commitment.EncodeAccountValue(&a)
	value := types.HexToHash(isValue)
	for _, addr := range []string{isAddr1, isAddr2} {
		tree.Set(qmdb.Hash(commitment.AccountKeyHash(types.HexToAddress(addr))), leaf)
	}
	for _, slot := range []string{isSlotA, isSlotB} {
		tree.Set(qmdb.Hash(commitment.StorageKeyHash(types.HexToAddress(isAddr1), types.HexToHash(slot))), value[:])
	}
	return tree
}

func runImportState(t *testing.T, tree *qmdb.Tree, rows ...string) (accounts, slots uint64, err error) {
	t.Helper()
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	root := types.Hash(tree.Root())
	data := []byte(`{"root":"` + root.Hex() + `"}` + "\n" + strings.Join(rows, "\n") + "\n")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, FileState), data, 0o600))
	sum := sha256.Sum256(data)
	m := &Manifest{Files: map[string]string{FileState: hex.EncodeToString(sum[:])}}
	db := memdb.NewTestDB(t)
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		var got stateRows
		got, err = importState(tx, tree, root, dir, m)
		accounts, slots = got.accounts, got.slots
		return nil
	}))
	return accounts, slots, err
}

func isRow(addr, storage string) string {
	return `{"address":"` + addr + `","balance":"0x0","nonce":"0x1"` + storage + `}`
}

func isStorage(slots ...string) string {
	var kvs []string
	for _, s := range slots {
		kvs = append(kvs, `"`+s+`":"`+isValue+`"`)
	}
	return `,"storage":{` + strings.Join(kvs, ",") + `}`
}

// A repeated or respelled slot must not pay for a missing row.
func TestImportStateStorageKeys(t *testing.T) {
	upper := "0x" + strings.ToUpper(isSlotA[2:])
	accounts, slots, err := runImportState(t, importStateTree(), isRow(isAddr1, isStorage(isSlotA, isSlotB)), isRow(isAddr2, ""))
	require.NoError(t, err)
	require.Equal(t, [2]uint64{2, 2}, [2]uint64{accounts, slots})
	_, _, err = runImportState(t, importStateTree(), isRow(isAddr1, isStorage(upper, isSlotB)), isRow(isAddr2, `,"storage":null`))
	require.NoError(t, err)

	const twice, form = "is listed twice", "not 0x and 64 hex digits"
	for _, tc := range []struct{ name, storage, want string }{
		{"same key", isStorage(isSlotA, isSlotB, isSlotA), twice},
		{"other case", isStorage(isSlotA, isSlotB, upper), twice},
		{"two storage objects", isStorage(isSlotA, isSlotB) + isStorage(isSlotA), twice},
		{"instead of the other slot", isStorage(isSlotA, upper), twice},
		{"short", isStorage(isSlotA, isSlotB, "0xab"), form},
		{"short, alone", isStorage("0xab", isSlotB), form},
		{"zero-padded short", isStorage(isSlotA, isSlotB, "0x00ab"), form},
		{"0X prefix", isStorage(isSlotA, isSlotB, "0X"+isSlotA[2:]), form},
		{"no prefix", isStorage(isSlotA, isSlotB, isSlotA[2:]), form},
		{"33 bytes", isStorage(isSlotA, isSlotB, "0x00"+isSlotA[2:]), form},
		{"not hex", isStorage(isSlotA, isSlotB, isSlotA[:65]+"g"), "invalid hex"},
		{"not an object", `,"storage":["` + isSlotA + `"]`, "not an object"},
		{"value not a string", `,"storage":{"` + isSlotA + `":7}`, "is not a string"},
	} {
		// Account 2 has no row: an extra match would hide it.
		_, _, err := runImportState(t, importStateTree(), isRow(isAddr1, tc.storage))
		require.ErrorContains(t, err, tc.want, tc.name)
	}
}

// What the exporter's row type writes for storage is what the importer takes.
func TestDumpAccountStorageRoundTrip(t *testing.T) {
	raw, err := json.Marshal(&DumpAccount{Address: isAddr1, Balance: "0x0", Nonce: "0x1", Storage: map[string]string{isSlotA: isValue, isSlotB: isValue}})
	require.NoError(t, err)
	var row jsonRow
	require.NoError(t, json.Unmarshal(raw, &row))
	v := types.HexToHash(isValue)
	require.Equal(t, rowStorage{types.HexToHash(isSlotA): v, types.HexToHash(isSlotB): v}, row.Storage)
}

// miscountIndex claims one key more than it holds.
type miscountIndex struct{ qmdb.Index }

func (m miscountIndex) Len() int { return m.Index.Len() + 1 }

// A failed walk of the live leaves stops the import; it is not a count.
func TestImportStateReportsWalkError(t *testing.T) {
	tree := qmdb.New()
	tree.SetIndex(miscountIndex{qmdb.NewMapIndex()})
	a := account.NewAccount()
	a.Nonce = 1
	tree.Set(qmdb.Hash(commitment.AccountKeyHash(types.HexToAddress(isAddr1))), commitment.EncodeAccountValue(&a))
	_, _, err := runImportState(t, tree, isRow(isAddr1, ""))
	require.ErrorContains(t, err, "count the empty-account leaves")
}

func TestCheckCoverage(t *testing.T) {
	for _, tc := range []struct {
		live, retained, matched, emptyRows uint64
		ok                                 bool
	}{
		{10, 0, 10, 0, true},
		{10, 2, 10, 2, true},
		{10, 2, 8, 0, true}, // the export's rule; the import refuses it apart
		{10, 0, 9, 0, false},
		{10, 0, 11, 0, false}, // more rows than leaves
		{10, 2, 11, 2, false},
		{10, 1, 10, 2, false},
		{10, 11, 0, 0, false},
	} {
		require.Equal(t, tc.ok, checkCoverage(tc.live, tc.retained, tc.matched, tc.emptyRows) == nil, "%+v", tc)
	}
}

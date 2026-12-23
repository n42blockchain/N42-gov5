// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package changeset

import (
	"bytes"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// n42Tables opens test databases with the node's table set (ChangeSetStaged
// is an N42 table).
func n42Tables(t *testing.T) {
	t.Helper()
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
}

func stagedFixture(t *testing.T, seed byte) (*ChangeSet, *ChangeSet) {
	t.Helper()
	acc, sto := NewAccountChangeSet(), NewStorageChangeSet()
	for i := byte(0); i < 5; i++ {
		k := bytes.Repeat([]byte{seed + i}, 20)
		v := []byte{}
		if i%2 == 0 {
			v = bytes.Repeat([]byte{i + 1}, int(i)+3)
		}
		if err := acc.Add(k, v); err != nil {
			t.Fatal(err)
		}
		sk := bytes.Repeat([]byte{seed + i}, 52)
		var sv []byte
		if i%3 != 0 {
			sv = []byte{i, i}
		}
		if err := sto.Add(sk, sv); err != nil {
			t.Fatal(err)
		}
	}
	return acc, sto
}

func dumpTable(t *testing.T, tx kv.Tx, table string) [][2][]byte {
	t.Helper()
	var out [][2][]byte
	if err := tx.ForEach(table, nil, func(k, v []byte) error {
		out = append(out, [2][]byte{bytes.Clone(k), bytes.Clone(v)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// RestoreStaged must produce exactly the rows WriteChangeSets' encoders write.
func TestStagedRestoreMatchesDirectEncode(t *testing.T) {
	defer SetPackedForTest(false)() // about the row form; packed_test.go has the other
	n42Tables(t)
	_, direct := memdb.NewTestTx(t)
	_, staged := memdb.NewTestTx(t)
	for _, n := range []uint64{7, 8, 9} {
		acc, sto := stagedFixture(t, byte(n*10))
		if err := EncodeAccounts(n, acc, func(k, v []byte) error { return direct.AppendDup(modules.AccountChangeSet, k, v) }); err != nil {
			t.Fatal(err)
		}
		if err := EncodeStorage(n, sto, func(k, v []byte) error { return direct.AppendDup(modules.StorageChangeSet, k, v) }); err != nil {
			t.Fatal(err)
		}
		acc, sto = stagedFixture(t, byte(n*10))
		if err := WriteStaged(staged, n, acc, sto); err != nil {
			t.Fatal(err)
		}
	}
	from, to, ok, err := StagedRange(staged)
	if err != nil || !ok || from != 7 || to != 9 {
		t.Fatalf("StagedRange = %d %d %v %v", from, to, ok, err)
	}
	// Restore out of order: later blocks already canonical must not matter.
	for _, n := range []uint64{9, 7, 8} {
		if r, err := RestoreStaged(staged, n); err != nil || !r {
			t.Fatalf("restore %d: %v %v", n, r, err)
		}
	}
	if r, err := RestoreStaged(staged, 8); err != nil || r {
		t.Fatalf("second restore: %v %v", r, err)
	}
	if _, _, ok, _ := StagedRange(staged); ok {
		t.Fatal("staged rows left after restore")
	}
	for _, table := range []string{modules.AccountChangeSet, modules.StorageChangeSet} {
		a, b := dumpTable(t, direct, table), dumpTable(t, staged, table)
		if len(a) != len(b) || len(a) == 0 {
			t.Fatalf("%s: %d rows direct, %d restored", table, len(a), len(b))
		}
		for i := range a {
			if !bytes.Equal(a[i][0], b[i][0]) || !bytes.Equal(a[i][1], b[i][1]) {
				t.Fatalf("%s row %d differs", table, i)
			}
		}
	}
}

func TestStagedTruncateAndGap(t *testing.T) {
	n42Tables(t)
	_, tx := memdb.NewTestTx(t)
	for n := uint64(10); n <= 14; n++ {
		acc, sto := stagedFixture(t, byte(n))
		if err := WriteStaged(tx, n, acc, sto); err != nil {
			t.Fatal(err)
		}
	}
	if err := TruncateStaged(tx, 12); err != nil {
		t.Fatal(err)
	}
	from, to, ok, _ := StagedRange(tx)
	if !ok || from != 10 || to != 11 {
		t.Fatalf("after truncate: %d-%d %v", from, to, ok)
	}
	for _, n := range []uint64{10, 11, 12, 20} {
		if err := ExtendHistoryLag(tx, n); err != nil {
			t.Fatal(err)
		}
	}
	gap, err := ReadHistoryGap(tx)
	if err != nil || !gap.Active || gap.From != 10 || gap.To != 20 {
		t.Fatalf("gap = %+v %v", gap, err)
	}
	if err := ExtendHistoryLag(tx, 5); err != nil { // a re-import below the range
		t.Fatal(err)
	}
	if lag, ok, _ := ReadHistoryLag(tx); !ok || lag.From != 5 || lag.To != 5 {
		t.Fatalf("lag after re-import = %+v", lag)
	}
	if err := DeleteHistoryLag(tx); err != nil {
		t.Fatal(err)
	}
	if err := TruncateStaged(tx, 0); err != nil {
		t.Fatal(err)
	}
	if gap, _ := ReadHistoryGap(tx); gap.Active {
		t.Fatalf("gap still active: %+v", gap)
	}
}

func TestStagedDecodeRejectsCorrupt(t *testing.T) {
	acc, sto := stagedFixture(t, 1)
	blob := EncodeStagedBlock(acc, sto)
	if _, _, err := DecodeStagedBlock(blob[:len(blob)-1]); err == nil {
		t.Fatal("truncated blob decoded")
	}
	if _, _, err := DecodeStagedBlock(append(bytes.Clone(blob), 0)); err == nil {
		t.Fatal("trailing byte accepted")
	}
}

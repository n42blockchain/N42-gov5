// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package changeset

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"testing"

	"github.com/n42blockchain/N42/lib/common/length"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// packedFixture is blocks 1..6 with 0, 1, 511, 512, 513 and 1600 changes.
// Every third value is empty (the account did not exist).
func packedFixture(t *testing.T) map[uint64]*ChangeSet {
	t.Helper()
	r := rand.New(rand.NewSource(7))
	out := map[uint64]*ChangeSet{}
	for i, n := range []int{0, 1, 511, 512, 513, 1600} {
		cs := NewAccountChangeSet()
		for j := 0; j < n; j++ {
			k := make([]byte, 20)
			r.Read(k)
			v := []byte{}
			if j%3 != 0 {
				v = make([]byte, 1+r.Intn(200))
				r.Read(v)
			}
			if err := cs.Add(k, v); err != nil {
				t.Fatal(err)
			}
		}
		sort.Sort(cs)
		out[uint64(i+1)] = cs
	}
	return out
}

func writeAccounts(tx kv.RwTx, n uint64, cs *ChangeSet) error {
	if packed {
		return AppendPacks(n, cs.Changes, func(k, v []byte) error { return tx.Put(modules.AccountChangePacks, k, v) })
	}
	return EncodeAccounts(n, cs, func(k, v []byte) error { return tx.AppendDup(modules.AccountChangeSet, k, v) })
}

// inBothForms runs f on the fixture stored in each form and compares what f
// reports.
func inBothForms(t *testing.T, f func(tx kv.RwTx, say func(string, ...any)) error) {
	t.Helper()
	n42Tables(t)
	fix := packedFixture(t)
	var said [2]string
	for i, on := range []bool{false, true} {
		restore := SetPackedForTest(on)
		db := memdb.NewTestDB(t)
		err := db.Update(context.Background(), func(tx kv.RwTx) error {
			for n := uint64(1); n <= 6; n++ {
				if err := writeAccounts(tx, n, fix[n]); err != nil {
					return err
				}
			}
			return f(tx, func(s string, a ...any) { said[i] += fmt.Sprintf(s, a...) + "\n" })
		})
		restore()
		if err != nil {
			t.Fatalf("packed %v: %v", on, err)
		}
	}
	if said[0] == "" || said[0] != said[1] {
		t.Fatalf("the two forms read differently (%d and %d bytes)", len(said[0]), len(said[1]))
	}
}

func TestPackedWalksReadAsRows(t *testing.T) {
	inBothForms(t, func(tx kv.RwTx, say func(string, ...any)) error {
		row := func(n uint64, k, v []byte) error { say("%d %x %x", n, k, v); return nil }
		from, err := availableFrom(tx, modules.AccountChangeSet)
		if err != nil {
			return err
		}
		say("from %d", from)
		for _, r := range [][2]uint64{{0, 100}, {3, 5}, {4, 4}, {6, 7}, {7, 9}} {
			say("range %v", r)
			if err := ForRange(tx, modules.AccountChangeSet, r[0], r[1], row); err != nil {
				return err
			}
		}
		say("each")
		if err := ForEach(tx, modules.AccountChangeSet, modules.EncodeBlockNumber(5), row); err != nil {
			return err
		}
		say("prefix")
		if err := ForPrefix(tx, modules.AccountChangeSet, modules.EncodeBlockNumber(3), row); err != nil {
			return err
		}
		stop := errors.New("stop")
		if err := ForEach(tx, modules.AccountChangeSet, nil, func(uint64, []byte, []byte) error { return stop }); !errors.Is(err, stop) {
			return fmt.Errorf("the walker's error is lost: %v", err)
		}
		if err := Truncate(tx, 5); err != nil {
			return err
		}
		say("after truncate")
		return ForEach(tx, modules.AccountChangeSet, nil, row)
	})
}

func TestPackedFindsWhatRowsFind(t *testing.T) {
	fix := packedFixture(t)
	inBothForms(t, func(tx kv.RwTx, say func(string, ...any)) error {
		find := func(n uint64, addr []byte) error {
			if packed {
				v, ok, err := FindAccountPacked(tx, n, addr)
				say("%d %x %v %x", n, addr, ok, v)
				return err
			}
			c, err := tx.CursorDupSort(modules.AccountChangeSet)
			if err != nil {
				return err
			}
			defer c.Close()
			v, err := c.SeekBothRange(modules.EncodeBlockNumber(n), addr)
			ok := bytes.HasPrefix(v, addr)
			if ok {
				v = v[20:]
			} else {
				v = nil
			}
			say("%d %x %v %x", n, addr, ok, v)
			return err
		}
		for n := uint64(0); n <= 8; n++ {
			addrs := [][]byte{make([]byte, 20), bytes.Repeat([]byte{0xff}, 20)}
			for m := uint64(1); m <= 6; m++ { // of this block and of others
				for i, c := range fix[m].Changes {
					if m == n || i%97 == 0 {
						near := bytes.Clone(c.Key)
						near[19]++
						addrs = append(addrs, c.Key, near)
					}
				}
			}
			for _, a := range addrs {
				if err := find(n, a); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func TestPackedRestoresStagedBlocks(t *testing.T) {
	fix := packedFixture(t)
	inBothForms(t, func(tx kv.RwTx, say func(string, ...any)) error {
		if err := Truncate(tx, 0); err != nil {
			return err
		}
		for _, n := range []uint64{6, 4, 1} {
			if err := WriteStaged(tx, n, fix[n], NewStorageChangeSet()); err != nil {
				return err
			}
			if ok, err := RestoreStaged(tx, n); err != nil || !ok {
				return fmt.Errorf("restore %d: %v %v", n, ok, err)
			}
		}
		return ForEach(tx, modules.AccountChangeSet, nil, func(n uint64, k, v []byte) error { say("%d %x %x", n, k, v); return nil })
	})
}

func TestPackedDeleteKeepsOtherBlocks(t *testing.T) {
	n42Tables(t)
	defer SetPackedForTest(true)()
	fix := packedFixture(t)
	db := memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		for n := uint64(1); n <= 6; n++ {
			if err := writeAccounts(tx, n, fix[n]); err != nil {
				return err
			}
		}
		if err := DeletePacked(tx, 4, 5); err != nil {
			return err
		}
		for n := uint64(1); n <= 6; n++ {
			has, err := HasPacked(tx, n)
			if err != nil || has != (n != 1 && n != 4 && n != 5) {
				return fmt.Errorf("block %d: has %v, %v", n, has, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPackedFormIsRefused(t *testing.T) {
	n42Tables(t)
	for _, on := range []bool{false, true} {
		restore := SetPackedForTest(on)
		db := memdb.NewTestDB(t)
		err := db.Update(context.Background(), func(tx kv.RwTx) error {
			if err := CheckPackedForm(tx); err != nil {
				return fmt.Errorf("empty store: %w", err)
			}
			if err := writeAccounts(tx, 3, packedFixture(t)[3]); err != nil {
				return err
			}
			if err := CheckPackedForm(tx); err != nil {
				return fmt.Errorf("own form: %w", err)
			}
			if err := RefusePackedStore(tx); errors.Is(err, ErrPackedForm) != on {
				return fmt.Errorf("RefusePackedStore: %v", err)
			}
			defer SetPackedForTest(!on)()
			if err := CheckPackedForm(tx); !errors.Is(err, ErrPackedForm) {
				return fmt.Errorf("other form taken: %v", err)
			}
			return nil
		})
		restore()
		if err != nil {
			t.Fatalf("packed %v: %v", on, err)
		}
	}
}

func TestPackedDamageIsAnError(t *testing.T) {
	n42Tables(t)
	defer SetPackedForTest(true)()
	addr := bytes.Repeat([]byte{5}, 20)
	good := append(bytes.Clone(addr), 3, 'a', 'b', 'c')
	for name, v := range map[string][]byte{
		"short address": good[:10],
		"no length":     good[:20],
		"short value":   good[:22],
		"endless":       append(bytes.Clone(addr), bytes.Repeat([]byte{0xff}, 11)...),
		"huge":          binary.AppendUvarint(bytes.Clone(addr), 1<<63),
	} {
		db := memdb.NewTestDB(t)
		if err := db.Update(context.Background(), func(tx kv.RwTx) error {
			if err := tx.Put(modules.AccountChangePacks, append(modules.EncodeBlockNumber(9), addr...), v); err != nil {
				return err
			}
			if _, _, err := FindAccountPacked(tx, 9, addr); err == nil {
				return errors.New("lookup took it")
			}
			if err := ForEach(tx, modules.AccountChangeSet, nil, func(uint64, []byte, []byte) error { return nil }); err == nil {
				return errors.New("walk took it")
			}
			return nil
		}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A program that reads single rows must not report a packed store as empty.
func TestRowReadersRefuseAPackedStore(t *testing.T) {
	n42Tables(t)
	db := memdb.NewTestDB(t)
	restore := SetPackedForTest(true)
	err := db.Update(context.Background(), func(tx kv.RwTx) error {
		for n, cs := range packedFixture(t) {
			if err := writeAccounts(tx, n, cs); err != nil {
				return err
			}
		}
		return nil
	})
	restore()
	if err != nil {
		t.Fatal(err)
	}
	defer SetPackedForTest(false)()
	none := func(uint64, []byte, []byte) error { t.Error("a row"); return nil }
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		for name, err := range map[string]error{
			"range":  ForRange(tx, modules.AccountChangeSet, 0, 100, none),
			"each":   ForEach(tx, modules.AccountChangeSet, nil, none),
			"prefix": ForPrefix(tx, modules.AccountChangeSet, modules.EncodeBlockNumber(1), none),
			"tool":   RefusePackedStore(tx),
		} {
			if !errors.Is(err, ErrPackedForm) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if err := ForEach(tx, modules.StorageChangeSet, nil, none); err != nil {
			t.Errorf("storage has one form: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestPackerMakesAppendPacks: entries given one by one make the same rows.
func TestPackerMakesAppendPacks(t *testing.T) {
	type row struct{ k, v string }
	for _, n := range []int{0, 1, PackEntries - 1, PackEntries, PackEntries + 1, 3*PackEntries + 7} {
		var changes []Change
		for i := range n {
			addr := make([]byte, length.Addr)
			binary.BigEndian.PutUint32(addr, uint32(i))
			changes = append(changes, Change{Key: addr, Value: bytes.Repeat([]byte{byte(i)}, i%200)})
		}
		var want, got []row
		if err := AppendPacks(7, changes, func(k, v []byte) error { want = append(want, row{string(k), string(v)}); return nil }); err != nil {
			t.Fatal(err)
		}
		p := Packer{Block: 7, Emit: func(k, v []byte) error { got = append(got, row{string(k), string(v)}); return nil }}
		for _, c := range changes {
			if err := p.Entry(AppendEntry(nil, c.Key, c.Value)); err != nil {
				t.Fatal(err)
			}
		}
		if err := p.Flush(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(want, got) {
			t.Fatalf("%d entries: %d rows, want %d", n, len(got), len(want))
		}
	}
}

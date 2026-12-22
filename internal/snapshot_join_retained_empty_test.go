// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// TestSnapshotJoinRetainedEmptyLeaf exports a chain whose QMDB tree holds
// empty-account leaves and imports the bundle on the default index. A leaf with
// a plain Account row is imported; a bundle with a leaf whose row is gone
// (retained: no state.jsonl row) is refused, and the exporter does not write
// one: it fails before the stage is complete. No profile-1 block writes either (see
// TestSnapshotJoinEmptyCountsEndToEnd), so they are put into the source state
// after block 1; header(2).Root and every later root commit to them.
func TestSnapshotJoinRetainedEmptyLeaf(t *testing.T) {
	retained, withRow := types.Address{0xa1}, types.Address{0xa2}
	for _, tc := range []struct {
		name              string
		addrs             []types.Address
		wantEmpty, wantRe uint64
	}{
		{"retained only", []types.Address{retained}, 0, 1},
		{"row only", []types.Address{withRow}, 1, 0},
		{"both", []types.Address{retained, withRow}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newP1SourceChain(t)
			m, stage, err := exportAtPivot3(t, f, tc.addrs, withRow)
			if tc.wantRe != 0 {
				want := fmt.Sprintf("%d empty-account leaves of the QMDB tree have no plain account row", tc.wantRe)
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("export: got %v, want an error with %q", err, want)
				}
				if _, err := os.Stat(filepath.Join(stage, snapshotjoin.FileStage)); !os.IsNotExist(err) {
					t.Fatalf("the refused export completed its stage: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("export the state: %v", err)
			}
			if m.EmptyAccounts != tc.wantEmpty || m.RetainedEmpty != tc.wantRe {
				t.Fatalf("manifest: %d empty rows, %d retained; want %d, %d", m.EmptyAccounts, m.RetainedEmpty, tc.wantEmpty, tc.wantRe)
			}

			joiner := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
			res, err := f.importInto(t, joiner, f.bundle, nil)
			if err != nil {
				t.Fatalf("import of a valid bundle: %v", err)
			}
			if res.LiveLeaves != m.LiveLeaves || res.Accounts != m.Accounts {
				t.Fatalf("imported %d leaves, %d accounts; exported %d, %d", res.LiveLeaves, res.Accounts, m.LiveLeaves, m.Accounts)
			}
			if got, want := readEmptyLeafState(t, joiner, withRow), (emptyLeafState{plainRow: true, plainEmpty: true, leafLive: true, leafEmpty: true}); got != want {
				t.Fatalf("joiner: %+v, want %+v", got, want)
			}

			// The empty leaf hides no missing or extra account, itself included.
			lines := readLines(t, filepath.Join(f.bundle, snapshotjoin.FileState))
			without := func(addr string) []string {
				keep := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return strings.Contains(l, `"address":"`+addr) })
				if len(keep) != len(lines)-1 {
					t.Fatalf("dropped %d rows, want 1", len(lines)-len(keep))
				}
				return keep
			}
			extra := `{"address":"0xffffffffffffffffffffffffffffffffffffff00","balance":"0x0","nonce":"0x0"}`
			for _, bad := range []struct {
				name, want string
				lines      []string
			}{
				{"missing account", "does not cover the QMDB tree", without("0xcc01")},
				{"missing empty account", "1 of 1 empty-account leaves have no row in state.jsonl: the bundle must not be used", without("0xa2")},
				{"extra empty account", "is not authenticated by the QMDB root", append(append([]string{}, lines...), extra)},
			} {
				dir := copyBundle(t, f.bundle)
				rewrite(t, dir, snapshotjoin.FileState, []byte(strings.Join(bad.lines, "\n")+"\n"))
				db := openP1DB(t, filepath.Join(t.TempDir(), "refused"))
				if _, err := f.importInto(t, db, dir, nil); err == nil || !strings.Contains(err.Error(), bad.want) {
					t.Fatalf("%s: got %v, want an error with %q", bad.name, err, bad.want)
				}
			}
		})
	}
}

// exportAtPivot3 runs f's chain to block 3, exports it there and adds the
// blocks that anchor it. The post-state of block 1 gains an empty-account leaf
// for each of empties, and a plain Account row for withRow if it is one.
// stageErr is the error of the state export; the chain then stays at block 3.
func exportAtPivot3(t *testing.T, f *p1Fixture, empties []types.Address, withRow types.Address) (m *snapshotjoin.Manifest, stage string, stageErr error) {
	t.Helper()
	f.pivot = 3
	other := types.Address{0xcc, 1}
	txs := [][]*transaction.Transaction{
		{f.b.sign(&other, 7, nil)}, {f.b.sign(&other, 1, nil)}, {}, {}, {}, {},
	}
	parent := f.genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	step := func(i int) {
		blk := f.b.child(parent, carried, txs[i])
		f.blocks = append(f.blocks, blk)
		parent = blk.Header().(*block.Header)
		carried = f.src.insert(t, blk)
		f.results = append(f.results, carried)
		if i > 0 {
			if err := f.src.bc.CommitToCanonical(f.blocks[i-1].Hash()); err != nil {
				t.Fatalf("commit block %d: %v", i, err)
			}
		}
	}
	step(0)
	tree := f.src.bc.qmdbRootComputer.Tree()
	for _, a := range empties {
		tree.Set(qmdb.Hash(commitment.AccountKeyHash(a)), []byte{0})
	}
	carried.Root = types.Hash(tree.Root())
	if err := f.src.db.Update(context.Background(), func(tx kv.RwTx) error {
		if slices.Contains(empties, withRow) {
			e := account.NewAccount()
			e.Initialised = true
			if err := tx.Put(modules.Account, withRow[:], commitment.EncodeAccountValue(&e)); err != nil {
				return err
			}
		}
		return rawdb.WriteExecutedResult(tx, f.blocks[0].Hash(), carried)
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < int(f.pivot); i++ {
		step(i)
	}
	f.bundle = filepath.Join(t.TempDir(), "bundle")
	stage = filepath.Join(t.TempDir(), "stage")
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	opts := snapshotjoin.ExportOptions{ChainID: f.cfg.ChainID.Uint64(), Wait: time.Second, Poll: 20 * time.Millisecond}
	if _, err := snapshotjoin.StageState(context.Background(), f.src.db, stage, opts); err != nil {
		return nil, stage, err
	}
	for i := int(f.pivot); i < len(txs); i++ {
		step(i)
	}
	m, err := snapshotjoin.FinishBundle(context.Background(), f.src.db, stage, f.bundle, opts)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	return m, stage, nil
}

// TestSnapshotJoinDuplicateSlotRefused: a slot listed a second time in another
// spelling must not hide the missing row of account 0xcc01.
func TestSnapshotJoinDuplicateSlotRefused(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	lines := readLines(t, filepath.Join(f.bundle, snapshotjoin.FileState))
	full := "0x" + strings.Repeat("0", 63) + "5"
	for spelling, want := range map[string]string{
		"0x05":            "not 0x and 64 hex digits",
		"0X" + full[2:]:   "not 0x and 64 hex digits",
		"0x00" + full[2:]: "not 0x and 64 hex digits",
		full:              "is listed twice",
	} {
		var out []string
		dropped, added := false, false
		for _, l := range lines {
			if strings.Contains(l, `"address":"0xcc01`) {
				dropped = true
				continue
			}
			if i := strings.Index(l, `"`+full+`":"`); i >= 0 && !added {
				value := l[i+len(full)+3:][:68] // the quoted 32-byte value
				l = l[:i] + `"` + spelling + `":` + value + "," + l[i:]
				added = true
			}
			out = append(out, l)
		}
		if !dropped || !added {
			t.Fatalf("dropped %v, added %v", dropped, added)
		}
		dir := copyBundle(t, f.bundle)
		rewrite(t, dir, snapshotjoin.FileState, []byte(strings.Join(out, "\n")+"\n"))
		db := openP1DB(t, filepath.Join(t.TempDir(), "refused"))
		if _, err := f.importInto(t, db, dir, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: got %v, want an error with %q", spelling, err, want)
		}
	}
}

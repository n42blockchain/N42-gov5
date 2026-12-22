// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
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

// emptyLeafState is what one address is in a database: a plain Account row
// (and whether it is empty), plain Storage rows, and the QMDB account leaf.
type emptyLeafState struct {
	plainRow, plainEmpty, plainStorage bool
	leafLive, leafEmpty                bool
}

func readEmptyLeafState(t *testing.T, db kv.RoDB, addr types.Address) emptyLeafState {
	t.Helper()
	var s emptyLeafState
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		enc, err := tx.GetOne(modules.Account, addr[:])
		if err != nil {
			return err
		}
		if len(enc) > 0 {
			s.plainRow = true
			var a account.StateAccount
			if err := a.DecodeForStorage(enc); err != nil {
				return err
			}
			s.plainEmpty = bytes.Equal(commitment.EncodeAccountValue(&a), []byte{0})
		}
		c, err := tx.Cursor(modules.Storage)
		if err != nil {
			return err
		}
		defer c.Close()
		k, _, err := c.Seek(addr[:])
		if err != nil {
			return err
		}
		s.plainStorage = k != nil && bytes.HasPrefix(k, addr[:])
		rc := commitment.NewQMDBRootComputer()
		rc.SetCold(tx)
		if err := rc.LoadFrom(tx); err != nil {
			return err
		}
		v, ok, err := rc.Tree().GetChecked(qmdb.Hash(commitment.AccountKeyHash(addr)))
		if err != nil {
			return err
		}
		s.leafLive, s.leafEmpty = ok, ok && bytes.Equal(v, []byte{0})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestSnapshotJoinEmptyCountsEndToEnd runs a real profile-1 chain whose
// genesis has an empty account without storage (e2), and
// whose first block sends zero value to a fresh address (e3, an EIP-161
// touch). It exports through ExportBundle (StageState, then finishBundle),
// so the manifest wiring is covered, and checks:
//   - the three counters equal what the source database holds for e1..e3,
//     read independently of the exporter;
//   - every live leaf is in exactly one bucket:
//     qmdb_live_leaves == accounts + storage_slots + retained_empty;
//   - the bundle imports, and the joiner keeps the same rows and leaves for
//     e1..e3 as the source.
func TestSnapshotJoinEmptyCountsEndToEnd(t *testing.T) {
	_, sender := v3Key(t)
	e1, e2, e3 := types.Address{0xe1}, types.Address{0xe2}, types.Address{0xe3}
	e4, e6 := types.Address{0xe4}, types.Address{0xe6}
	// Init code: CALL e4 with value 0 (a touch from inside the EVM), then stop.
	callInit := append(append([]byte{0x60, 0, 0x60, 0, 0x60, 0, 0x60, 0, 0x60, 0, 0x73}, e4[:]...), 0x5a, 0xf1, 0x00)
	// Init code: SELFDESTRUCT to e6 (zero balance, so e6 is touched with 0).
	sdInit := append(append([]byte{0x73}, e6[:]...), 0xff)
	other := types.Address{0xcc, 1}

	var g map[string]any
	if err := json.Unmarshal(v1GenesisJSON(t), &g); err != nil {
		t.Fatal(err)
	}
	alloc, _ := g["alloc"].(map[string]any)
	if alloc == nil {
		alloc = map[string]any{}
		g["alloc"] = alloc
	}
	alloc[strings.ToLower(sender.Hex())] = map[string]any{"balance": v3SenderBalanceWei}
	// e1, an empty account with storage, cannot come from a profile-1
	// genesis: ValidateProfile1 refuses a storage-only alloc entry (A7).
	alloc[strings.ToLower(e2.Hex())] = map[string]any{"balance": "0x0"}
	raw, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}

	f, _ := newP1SourceChainFrom(t, raw)
	f.pivot = 3
	srcDB, cfg, genesis := f.src.db, f.cfg, f.genesis
	txs := [][]*transaction.Transaction{
		{f.b.sign(&e3, 0, nil), f.b.sign(&other, 7, nil), f.b.sign(nil, 0, callInit), f.b.sign(nil, 0, sdInit)},
		{f.b.sign(&other, 1, nil)},
		{},
		// above the pivot: e1..e3 untouched
		{f.b.sign(&other, 2, nil)},
		{},
		{},
	}
	parent := genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	build := func(i int) *block.Block {
		blk := f.b.child(parent, carried, txs[i])
		f.blocks = append(f.blocks, blk)
		parent = blk.Header().(*block.Header)
		return blk
	}
	commit := func(blk *block.Block) {
		if err := f.src.bc.CommitToCanonical(blk.Hash()); err != nil {
			t.Fatalf("commit block %d: %v", blk.Number64().Uint64(), err)
		}
	}
	for i := 0; i < int(f.pivot); i++ {
		carried = f.src.insert(t, build(i))
		f.results = append(f.results, carried)
		if i > 0 {
			commit(f.blocks[i-1])
		}
	}
	f.bundle = filepath.Join(t.TempDir(), "bundle")
	stateRead := make(chan struct{})
	type exported struct {
		m   *snapshotjoin.Manifest
		err error
	}
	done := make(chan exported, 1)
	go func() {
		m, err := snapshotjoin.ExportBundle(context.Background(), srcDB, f.bundle, snapshotjoin.ExportOptions{
			ChainID: cfg.ChainID.Uint64(), Wait: time.Minute, Poll: 20 * time.Millisecond,
			OnStateRead: func(uint64, types.Hash) { close(stateRead) },
		})
		done <- exported{m, err}
	}()
	select {
	case <-stateRead:
	case r := <-done:
		t.Fatalf("export ended before reading the state: %v", r.err)
	}
	// e1..e3 are read before any block above the pivot is applied.
	src := map[types.Address]emptyLeafState{}
	for _, a := range []types.Address{e1, e2, e3, e4, e6, other} {
		src[a] = readEmptyLeafState(t, srcDB, a)
		t.Logf("source %s: %+v", a.Hex(), src[a])
	}
	for i := int(f.pivot); i < len(txs); i++ {
		carried = f.src.insert(t, build(i))
		f.results = append(f.results, carried)
		commit(f.blocks[i-1])
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("export: %v", r.err)
	}
	m := r.m
	t.Logf("manifest: accounts %d slots %d live %d empty %d empty+storage %d retained %d",
		m.Accounts, m.StorageSlots, m.LiveLeaves, m.EmptyAccounts, m.EmptyWithStorage, m.RetainedEmpty)

	var wantEmpty, wantWith, wantRetained uint64
	for _, s := range src {
		switch {
		case s.plainRow && s.plainEmpty:
			wantEmpty++
			if s.plainStorage {
				wantWith++
			}
		case !s.plainRow && s.leafEmpty:
			wantRetained++
		}
	}
	if m.EmptyAccounts != wantEmpty || m.EmptyWithStorage != wantWith || m.RetainedEmpty != wantRetained {
		t.Fatalf("manifest empty %d / with storage %d / retained %d, source database %d / %d / %d",
			m.EmptyAccounts, m.EmptyWithStorage, m.RetainedEmpty, wantEmpty, wantWith, wantRetained)
	}
	if m.LiveLeaves != m.Accounts+m.StorageSlots+m.RetainedEmpty {
		t.Fatalf("live %d != accounts %d + slots %d + retained %d: a live key is in no bucket or two",
			m.LiveLeaves, m.Accounts, m.StorageSlots, m.RetainedEmpty)
	}
	// The manifest on disk says the same as the returned one.
	b, err := snapshotjoin.ReadBundle(f.bundle, true)
	if err != nil {
		t.Fatal(err)
	}
	if disk := b.Manifest; (disk.EmptyAccounts != m.EmptyAccounts || disk.EmptyWithStorage != m.EmptyWithStorage || disk.RetainedEmpty != m.RetainedEmpty) {
		t.Fatalf("bundle.json counters %+v differ from the export's %+v", b.Manifest, m)
	}

	joiner := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	if _, err := f.importInto(t, joiner, f.bundle, nil); err != nil {
		t.Fatalf("import: %v", err)
	}
	for _, a := range []types.Address{e1, e2, e3, e4, e6} {
		got := readEmptyLeafState(t, joiner, a)
		t.Logf("joiner %s: %+v", a.Hex(), got)
		if got != src[a] {
			t.Fatalf("joiner %s is %+v, source %+v", a.Hex(), got, src[a])
		}
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// format2Stage builds a source chain with a stage of its block 4 for format,
// and blocks 5 to 7 on top of it. results holds the result of each block.
func format2Stage(t *testing.T, format string) (f *p1Fixture, stage string, hashes map[uint64]types.Hash, results map[uint64]rawdb.ExecutedResult) {
	t.Helper()
	f, _ = newP1SourceChain(t)
	stage = t.TempDir()
	hashes, results = map[uint64]types.Hash{}, map[uint64]rawdb.ExecutedResult{}
	parent := f.genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	for n := uint64(1); n <= 7; n++ {
		blk := f.b.child(parent, carried, nil)
		carried = f.src.insert(t, blk)
		parent = blk.Header().(*block.Header)
		if err := f.src.bc.CommitToCanonical(parent.Hash()); err != nil {
			t.Fatal(err)
		}
		hashes[n], results[n] = parent.Hash(), carried
		if n == 4 {
			if _, err := snapshotjoin.StageState(context.Background(), f.src.db, stage, snapshotjoin.ExportOptions{Format: format}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return f, stage, hashes, results
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A bundle of the second layout names the root this node had after block P+1.
// The export waits for that execution, and refuses a root that the header above
// contradicts. Nothing is published by a refused one.
func TestExportWaitsForTheNextBlocksExecution(t *testing.T) {
	f, stage, hashes, results := format2Stage(t, "")
	ctx := context.Background()
	setResult := func(r *rawdb.ExecutedResult) {
		if err := f.src.db.Update(ctx, func(tx kv.RwTx) error {
			if r == nil {
				h := hashes[5]
				return tx.Delete(modules.ExecutedResult, h[:])
			}
			return rawdb.WriteExecutedResult(tx, hashes[5], *r)
		}); err != nil {
			t.Fatal(err)
		}
	}
	good, wrong := results[5], results[5]
	wrong.Root[0] ^= 1
	for _, c := range []struct {
		name   string
		result *rawdb.ExecutedResult
		want   string
	}{
		{"not-executed", nil, "block 5 is not executed yet"},
		{"other-root", &wrong, "header(6) carries"},
	} {
		setResult(c.result)
		dir := filepath.Join(t.TempDir(), c.name)
		_, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, dir, snapshotjoin.ExportOptions{Wait: 100 * time.Millisecond, Poll: 10 * time.Millisecond})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: export = %v, want %q", c.name, err, c.want)
		}
		if names := dirNames(t, dir); len(names) != 0 {
			t.Fatalf("%s: a refused export published %v", c.name, names)
		}
	}

	// The execution arrives while the export waits.
	setResult(nil)
	dir := filepath.Join(t.TempDir(), "bundle")
	type done struct {
		m   *snapshotjoin.Manifest
		err error
	}
	c := make(chan done, 1)
	go func() {
		m, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, dir, snapshotjoin.ExportOptions{Wait: time.Minute, Poll: 10 * time.Millisecond})
		c <- done{m, err}
	}()
	time.Sleep(200 * time.Millisecond)
	setResult(&good)
	r := <-c
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.m.Format != snapshotjoin.ManifestFormat2 || r.m.NextStateRoot != good.Root.Hex() || r.m.AnchorNumber != 5 || len(r.m.Files) != 8 {
		t.Fatalf("manifest %+v, want the root %x of block 5", r.m, good.Root)
	}
	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	res, err := f.importInto(t, db, dir, nil)
	if err != nil || !res.NextBlockStored || res.Pivot != 4 {
		t.Fatalf("import = %+v, %v", res, err)
	}
	// The same stage gives the same bytes again.
	again, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, filepath.Join(t.TempDir(), "again"), snapshotjoin.ExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for name, sum := range r.m.Files {
		if again.Files[name] != sum {
			t.Fatalf("%s: %s the second time, %s the first", name, again.Files[name], sum)
		}
	}
}

// A stage made for the first layout has no codes: it gives a bundle of that
// layout and is refused for the second.
func TestFinishBundleOfAFormat1Stage(t *testing.T) {
	f, stage, _, _ := format2Stage(t, snapshotjoin.ManifestFormat1)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "second")
	if _, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, dir, snapshotjoin.ExportOptions{}); err == nil || !strings.Contains(err.Error(), "has no codes.bin") {
		t.Fatalf("export = %v", err)
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Fatalf("a refused export published %v", names)
	}
	dir = filepath.Join(t.TempDir(), "first")
	m, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, dir, snapshotjoin.ExportOptions{Format: snapshotjoin.ManifestFormat1})
	if err != nil {
		t.Fatal(err)
	}
	if _, codes := m.Files[snapshotjoin.FileCodes]; codes || m.Format != snapshotjoin.ManifestFormat1 || m.NextStateRoot != "" {
		t.Fatalf("manifest %+v has parts of the second layout", m)
	}
	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	if _, err := f.importInto(t, db, dir, nil); err != nil {
		t.Fatal(err)
	}
}

func TestExportOptionsOfFormat2(t *testing.T) {
	for _, opts := range []snapshotjoin.ExportOptions{
		{AllowLaterAnchor: true},
		{OmitEmptyCounts: true},
		{Format: "n42-cp1-bundle/3"},
	} {
		dir := filepath.Join(t.TempDir(), "bundle")
		if _, err := snapshotjoin.ExportBundle(context.Background(), nil, dir, opts); err == nil {
			t.Fatalf("%+v was taken", opts)
		}
		if names := dirNames(t, dir); len(names) != 0 {
			t.Fatalf("%+v left %v", opts, names)
		}
	}
}

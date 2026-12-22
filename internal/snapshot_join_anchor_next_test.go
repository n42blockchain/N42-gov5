// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// TestExportInsistsOnTheNextBlocksCertificate: no header carries the commit
// QC of pivot+1 and the next one names pivot+2. The export refuses at once,
// not at the end of its wait, unless a later anchor is allowed.
func TestExportInsistsOnTheNextBlocksCertificate(t *testing.T) {
	f, _ := newP1SourceChain(t)
	const pivot = 4
	f.b.omitQC = map[uint64]bool{pivot + 2: true}
	ctx, chainID := context.Background(), f.cfg.ChainID.Uint64()
	stage := t.TempDir()
	parent := f.genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	for n := 1; n <= pivot+3; n++ {
		prev := parent
		blk := f.b.child(parent, carried, nil)
		carried = f.src.insert(t, blk)
		parent = blk.Header().(*block.Header)
		if n > 1 {
			if err := f.src.bc.CommitToCanonical(prev.Hash()); err != nil {
				t.Fatal(err)
			}
		}
		if n == pivot {
			if _, err := snapshotjoin.StageState(ctx, f.src.db, stage, snapshotjoin.ExportOptions{ChainID: chainID}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := f.src.bc.CommitToCanonical(parent.Hash()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, filepath.Join(t.TempDir(), "strict"), snapshotjoin.ExportOptions{Wait: time.Minute, Poll: 20 * time.Millisecond})
	if !errors.Is(err, snapshotjoin.ErrAnchorNotNext) {
		t.Fatalf("export = %v, want ErrAnchorNotNext", err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("the refusal took %s", d)
	}
	m, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, filepath.Join(t.TempDir(), "later"), snapshotjoin.ExportOptions{AllowLaterAnchor: true})
	if err != nil {
		t.Fatal(err)
	}
	if m.PivotNumber != pivot || m.AnchorNumber != pivot+2 {
		t.Fatalf("pivot %d anchor %d, want %d and %d", m.PivotNumber, m.AnchorNumber, pivot, pivot+2)
	}
}

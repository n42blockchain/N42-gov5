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
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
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
	m, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, filepath.Join(t.TempDir(), "later"), snapshotjoin.ExportOptions{Format: snapshotjoin.ManifestFormat1, AllowLaterAnchor: true})
	if err != nil {
		t.Fatal(err)
	}
	if m.PivotNumber != pivot || m.AnchorNumber != pivot+2 {
		t.Fatalf("pivot %d anchor %d, want %d and %d", m.PivotNumber, m.AnchorNumber, pivot, pivot+2)
	}
}

// TestExportWaitsForTheNextBlocksCertificate: the node's last committed QC
// names pivot+2, header pivot+2 carries none and pivot+3 is not stored yet.
// A later header may still carry the QC of pivot+1, so the export waits, and
// it succeeds once that header is there.
func TestExportWaitsForTheNextBlocksCertificate(t *testing.T) {
	f, _ := newP1SourceChain(t)
	const pivot = 4
	f.b.omitQC = map[uint64]bool{pivot + 2: true}
	ctx, stage := context.Background(), t.TempDir()
	parent := f.genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	var next *block.Header // pivot+1
	step := func() {
		blk := f.b.child(parent, carried, nil)
		carried = f.src.insert(t, blk)
		parent = blk.Header().(*block.Header)
		if err := f.src.bc.CommitToCanonical(parent.Hash()); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= pivot+2; n++ {
		step()
		switch n {
		case pivot:
			if _, err := snapshotjoin.StageState(ctx, f.src.db, stage, snapshotjoin.ExportOptions{}); err != nil {
				t.Fatal(err)
			}
		case pivot + 1:
			next = parent
		}
	}
	qc := f.b.commitQC(pivot+2, parent.Hash(), 0, 1, 2)
	if err := f.src.db.Update(ctx, func(tx kv.RwTx) error {
		return hotstuff.SaveConsensusState(tx, &hotstuff.ConsensusState{View: pivot + 3, LockedQC: *qc, LastCommittedQC: *qc})
	}); err != nil {
		t.Fatal(err)
	}
	const wait = 500 * time.Millisecond
	start := time.Now()
	_, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, filepath.Join(t.TempDir(), "early"), snapshotjoin.ExportOptions{Wait: wait, Poll: 20 * time.Millisecond})
	if !errors.Is(err, snapshotjoin.ErrAnchorNotNext) || time.Since(start) < wait {
		t.Fatalf("export = %v after %s, want ErrAnchorNotNext after the whole wait", err, time.Since(start))
	}
	f.b.older = next
	step()
	m, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, filepath.Join(t.TempDir(), "late"), snapshotjoin.ExportOptions{})
	if err != nil || m.AnchorNumber != pivot+1 {
		t.Fatalf("export = %+v, %v; want the anchor on %d", m, err, pivot+1)
	}
}

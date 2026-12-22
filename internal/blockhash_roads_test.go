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
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// TestBlockHashRoads runs one chain longer than the BLOCKHASH window, whose
// last blocks store the hashes at distances 1, 2, 3, 255, 256 and 257, over
// every road that imports it: block by block, the catch-up pipeline (the
// distances fall inside a batch, across its border and into the store), and a
// node started from a bundle (they reach below its pivot, down to the last
// header it carries). Every road must end in the source's results.
func TestBlockHashRoads(t *testing.T) {
	const pivot, last = 262, 274
	depths := []uint16{1, 2, 3, 255, 256, 257}
	f, sender := newP1SourceChain(t)
	f.pivot = pivot
	probe := crypto.CreateAddress(sender, 0)

	parent := f.genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	extend := func(n int) {
		var txs []*transaction.Transaction
		switch {
		case n == 1:
			txs = append(txs, f.b.sign(nil, 0, hashProbeInitcode(depths)))
		case n > pivot-6:
			txs = append(txs, f.b.sign(&probe, 0, nil))
		}
		blk := f.b.child(parent, carried, txs)
		f.blocks = append(f.blocks, blk)
		parent = blk.Header().(*block.Header)
		carried = f.src.insert(t, blk)
		f.results = append(f.results, carried)
		if n > 1 {
			if err := f.src.bc.CommitToCanonical(f.blocks[n-2].Hash()); err != nil {
				t.Fatal(err)
			}
		}
		if n > pivot-6 {
			requireAncestorHashes(t, f.src.db, f.genesis, f.blocks, probe, n-1, depths)
		}
	}
	for n := 1; n <= pivot; n++ {
		extend(n)
	}
	f.bundle = filepath.Join(t.TempDir(), "bundle")
	stateRead, done := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := snapshotjoin.ExportBundle(context.Background(), f.src.db, f.bundle, snapshotjoin.ExportOptions{
			ChainID: f.cfg.ChainID.Uint64(), Wait: time.Minute, Poll: 20 * time.Millisecond,
			OnStateRead: func(uint64, types.Hash) { close(stateRead) },
		})
		done <- err
	}()
	select {
	case <-stateRead:
	case err := <-done:
		t.Fatalf("export ended before reading the state: %v", err)
	}
	for n := pivot + 1; n <= last; n++ {
		extend(n)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	for _, batch := range []int{1, 3, 8} {
		c := &cupChain{cfg: f.cfg, genesis: f.genesis, hs: f.b.hs, blocks: f.blocks, results: f.results}
		n := cupOpen(t, filepath.Join(t.TempDir(), "pipe"), c)
		n.bc.SetCatchUpPipeline(true)
		n.bc.SetCatchUpPipelineBatch(batch)
		if got, err := cupPipe(t, n, c, 0, last, 32, nil); err != nil || got != last {
			t.Fatalf("batch %d: %d of %d blocks, %v", batch, got, last, err)
		}
		requireAncestorHashes(t, n.db, f.genesis, f.blocks, probe, last-1, depths)
		if got := n.bc.qmdbRootComputer.Root(); got != f.results[last-1].Root {
			t.Fatalf("batch %d: root %x, want %x", batch, got, f.results[last-1].Root)
		}
	}

	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	if _, err := f.importInto(t, db, f.bundle, nil); err != nil {
		t.Fatal(err)
	}
	joiner := startP1Node(t, db, f.genesis, f.cfg, f.b.hs)
	join := func(n int) {
		t.Helper()
		if got := joiner.insert(t, f.blocks[n-1]); got != f.results[n-1] {
			t.Fatalf("block %d executed to %+v on the joiner, %+v on the source", n, got, f.results[n-1])
		}
		requireAncestorHashes(t, db, f.genesis, f.blocks, probe, n-1, depths)
	}
	join(pivot + 1)

	// A header lost inside the window stops the import as a fault of the
	// node. The block is not blamed, and imports once the header is back.
	lost := f.blocks[pivot-101].Header().(*block.Header)
	next := f.blocks[pivot+1]
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Delete(modules.Headers, modules.HeaderKey(lost.Number.Uint64(), lost.Hash()))
	}); err != nil {
		t.Fatal(err)
	}
	_, err := joiner.bc.InsertChain([]block.IBlock{next})
	if !errors.Is(err, ErrAncestorHashUnknown) || !consensus.IsInternalError(err) || errors.Is(err, consensus.ErrExecutionInvalid) {
		t.Fatalf("import with a lost ancestor header: %v", err)
	}
	if joiner.bc.HasBlock(next.Hash(), next.Number64().Uint64()) {
		t.Fatal("the refused block is stored")
	}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, lost)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for n := pivot + 2; n <= last; n++ {
		join(n)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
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

// The export refuses the pivot block and the block after it when their stored
// verifiers or rewards do not read.
func TestExportRefusesAnUnreadBody(t *testing.T) {
	const pivot = 4
	export := func(damaged int, table string) error {
		t.Helper()
		f, _ := newP1SourceChain(t)
		parent := f.genesis.Header().(*block.Header)
		carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
		// insert imports block n, which carries the commit certificate of block
		// n-1, commits that one, and damages block n if it is the one.
		insert := func(n int) error {
			blk := f.b.child(parent, carried, nil)
			carried = f.src.insert(t, blk)
			if n > 1 {
				if err := f.src.bc.CommitToCanonical(parent.Hash()); err != nil {
					return err
				}
			}
			parent = blk.Header().(*block.Header)
			if n != damaged {
				return nil
			}
			return f.src.db.Update(context.Background(), func(tx kv.RwTx) error {
				return tx.Put(table, modules.BlockBodyKey(uint64(n), blk.Hash()), make([]byte, 41))
			})
		}
		for n := 1; n <= pivot; n++ {
			if err := insert(n); err != nil {
				t.Fatal(err)
			}
		}
		stateRead, done := make(chan struct{}), make(chan error, 1)
		go func() {
			_, err := snapshotjoin.ExportBundle(context.Background(), f.src.db, filepath.Join(t.TempDir(), "bundle"), snapshotjoin.ExportOptions{
				ChainID: f.cfg.ChainID.Uint64(), Wait: 20 * time.Second, Poll: 20 * time.Millisecond,
				OnStateRead: func(uint64, types.Hash) { close(stateRead) }})
			done <- err
		}()
		select {
		case <-stateRead:
		case err := <-done:
			return err
		}
		for n := pivot + 1; n <= pivot+3; n++ {
			if err := insert(n); err != nil {
				t.Fatal(err)
			}
		}
		return <-done
	}
	if err := export(0, ""); err != nil {
		t.Fatalf("undamaged: %v", err)
	}
	for _, table := range []string{modules.BlockVerify, modules.BlockRewards} {
		if err := export(pivot, table); !errors.Is(err, rawdb.ErrRecordLength) || !strings.Contains(err.Error(), "applied block 4") {
			t.Errorf("%s of the pivot: %v", table, err)
		}
		if err := export(pivot+1, table); !errors.Is(err, rawdb.ErrRecordLength) || !strings.Contains(err.Error(), "stored block 5") {
			t.Errorf("%s of the block after the pivot: %v", table, err)
		}
	}
}

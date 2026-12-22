// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txindexer

import (
	"context"
	"sync"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/txlookup"
	"github.com/n42blockchain/N42/internal/txtailcap"
)

func limitTestIndexer(t *testing.T, maxTx int) *Indexer {
	t.Helper()
	t.Setenv("N42_TXINDEX_SEAL_MIN_TX", "1000")
	t.Setenv("N42_TXINDEX_KEEP_BLOCKS", "2")
	dir := t.TempDir()
	svc, err := txlookup.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	x := &Indexer{ctx: context.Background(), txIndexDir: dir, txTail: txlookup.NewTail(), txSegments: svc,
		tailCap: txtailcap.New(maxTx)}
	t.Cleanup(func() {
		x.tailCap.Close()
		x.txIndexMu.Lock()
		if x.txSegments != nil {
			x.txSegments.Close()
		}
		x.txIndexMu.Unlock()
	})
	return x
}

func limitTestBlock(n uint64, txs int) []types.Hash {
	hashes := make([]types.Hash, txs)
	for i := range hashes {
		hashes[i] = boundedTestHash(n, i)
	}
	return hashes
}

// TestTailLimitEnteredByAddLeftBySeal drives the real tail and sealer: Add
// enters the limit at max, a seal that takes the tail to 75% or less leaves it.
func TestTailLimitEnteredByAddLeftBySeal(t *testing.T) {
	x := limitTestIndexer(t, 8000)
	for n := uint64(1); n <= 7; n++ {
		x.Add(n, limitTestBlock(n, 1000))
	}
	if txtailcap.Limited() {
		t.Fatal("limited under the mark")
	}
	x.Add(8, limitTestBlock(8, 1000))
	if !txtailcap.Limited() {
		t.Fatal("not limited at the mark")
	}
	x.Add(9, limitTestBlock(9, 1000)) // a follower's import while limited
	if got := x.txTail.TxCount(); got != 9000 {
		t.Fatalf("tail %d", got)
	}
	if !x.sealTxIndexOnce() { // three segments of one block: 6000 left
		t.Fatal("nothing sealed")
	}
	if txtailcap.Limited() {
		t.Fatalf("still limited at %d", x.txTail.TxCount())
	}
	if s := x.tailCap.State(); s.Entries != 1 || s.Total <= 0 {
		t.Fatalf("state %+v", s)
	}
}

// TestTailLimitOff: without a limit a large tail never sets the flag.
func TestTailLimitOff(t *testing.T) {
	x := limitTestIndexer(t, 0)
	if x.tailCap != nil {
		t.Fatal("a gate with the switch off")
	}
	for n := uint64(1); n <= 9; n++ {
		x.Add(n, limitTestBlock(n, 1000))
	}
	x.sealTxIndexOnce()
	if txtailcap.Limited() {
		t.Fatal("limited with the switch off")
	}
}

// TestTailLimitConcurrent runs Add, the sealer and flag reads together; the
// flag must match the tail once they stop.
func TestTailLimitConcurrent(t *testing.T) {
	x := limitTestIndexer(t, 4000)
	const blocks = 60
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			x.sealTxIndexOnce()
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			_ = txtailcap.Limited()
			_ = x.tailCap.State()
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	for n := uint64(1); n <= blocks; n++ {
		x.Add(n, limitTestBlock(n, 500))
	}
	close(stop)
	wg.Wait()
	for x.sealTxIndexOnce() {
	}
	// What cannot be sealed: two kept blocks and less than one segment.
	if n := x.txTail.TxCount(); n > 2000 || txtailcap.Limited() {
		t.Fatalf("tail %d, limited %v", n, txtailcap.Limited())
	}
}

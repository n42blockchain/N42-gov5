// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
)

var errCaptureSink = errors.New("injected sink failure")

// failingRows is a row buffer that refuses its first leaf blob: the entry and
// dead rows are in, and some twigs have their row.
type failingRows struct{ captureRows }

func (f *failingRows) Put(table string, key, value []byte) error {
	if table == qmdb.LeavesTable {
		return errCaptureSink
	}
	return f.captureRows.Put(table, key, value)
}

// applyCaptured runs a block as the lag writer does: root, capture with the
// eviction of the block before, replay in a transaction. fail breaks the
// first capture; the tree is then reloaded and the block runs again.
func (n *switchNode) applyCaptured(t *testing.T, workers int, accts map[types.Address]*account.StateAccount, fail bool) (types.Hash, []qmdb.FlushRow) {
	t.Helper()
	prev := qmdb.CaptureWorkers
	qmdb.CaptureWorkers = workers
	defer func() { qmdb.CaptureWorkers = prev }()

	capture := func(sink qmdb.Putter) (types.Hash, error) {
		tx, err := n.db.BeginRo(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		n.rc.SetCold(tx)
		root, err := n.rc.ComputeRoot(accts, nil)
		if err != nil {
			t.Fatal(err)
		}
		n.last = n.rc.TakeUndo()
		_, err = n.rc.StartFlushToFrom(sink, true, tx, tx.Rollback).Wait()
		return root, err
	}
	if fail {
		if _, err := capture(&failingRows{}); !errors.Is(err, errCaptureSink) {
			t.Fatalf("the capture did not fail: %v", err)
		}
		n.db.Close()
		n.open(t)
	}
	buf := &captureRows{}
	root, err := capture(buf)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.db.Update(t.Context(), func(tx kv.RwTx) error { return buf.replay(tx) }); err != nil {
		t.Fatal(err)
	}
	n.rc.CommitFlushed()
	return root, buf.rows
}

// TestCaptureWorkersSameRowsOnDisk: with N42_QMDB_CAPTURE_WORKERS a chain of
// random blocks leaves the serial capture's row buffer, undo record and rows
// of every table, block by block, over failed captures and reopened databases.
func TestCaptureWorkersSameRowsOnDisk(t *testing.T) {
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })

	sizes := []int{5000, 0, 3, 7000, 1100, 6000, 9000, 12, 8000, 4000, 7000, 9000}
	if testing.Short() {
		sizes = sizes[:7]
	}
	workers := []int{0, 2, 8, 64}
	for _, pack := range []bool{false, true} {
		for _, lag := range []int{0, 2} {
			t.Run(fmt.Sprintf("pack=%v/lag=%d", pack, lag), func(t *testing.T) {
				defer qmdb.SetEntryPackForTest(pack)()
				rng := rand.New(rand.NewSource(int64(17 + lag)))
				nodes := make([]*switchNode, len(workers))
				for i := range workers {
					nodes[i] = &switchNode{lag: lag, dir: filepath.Join(t.TempDir(), fmt.Sprint(i))}
					nodes[i].open(t)
					defer func() { nodes[i].db.Close() }()
				}
				known, total := map[int]bool{}, map[string]int{}
				for b, size := range sizes {
					accts, kinds := switchBlock(rng, size, 12_000, known)
					for k, v := range kinds {
						total[k] += v
					}
					fail := b == 3 || b == 6
					var root types.Hash
					var rows []qmdb.FlushRow
					var stored map[string][]byte
					for i, n := range nodes {
						got, buf := n.applyCaptured(t, workers[i], maps.Clone(accts), fail)
						if i == 0 {
							root, rows, stored = got, buf, n.rows(t)
							continue
						}
						if got != root || !bytes.Equal(n.last.Marshal(), nodes[0].last.Marshal()) {
							t.Fatalf("block %d, %d workers: root or undo record differs", b, workers[i])
						}
						if !reflect.DeepEqual(buf, rows) {
							t.Fatalf("block %d, %d workers: the captured rows differ", b, workers[i])
						}
						if !reflect.DeepEqual(n.rows(t), stored) {
							t.Fatalf("block %d, %d workers: the stored rows differ", b, workers[i])
						}
					}
					if b%4 == 3 {
						for i, n := range nodes {
							n.db.Close()
							n.open(t)
							if got := n.rc.Root(); got != root {
								t.Fatalf("block %d, %d workers: root %x after a reload, want %x", b, workers[i], got[:8], root[:8])
							}
						}
					}
				}
				if len(total) != 4 {
					t.Fatalf("the blocks lack a kind of change: %v", total)
				}
			})
		}
	}
}

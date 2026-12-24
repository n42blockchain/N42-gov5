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
func (n *switchNode) applyCaptured(t *testing.T, workers int, once bool, accts map[types.Address]*account.StateAccount, fail bool) (types.Hash, []qmdb.FlushRow) {
	t.Helper()
	prev := qmdb.CaptureWorkers
	qmdb.CaptureWorkers = workers
	defer func() { qmdb.CaptureWorkers = prev }()
	defer qmdb.SetPackDelOnceForTest(once)()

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
		c := n.rc.StartFlushToFrom(sink, true, tx, tx.Rollback)
		_, err = c.Wait()
		if err != nil && c.Stats().Finish != 0 {
			t.Fatal("a failed capture reports the finish of the one before")
		}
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

// withoutRepeats leaves out the pack deletes that repeat an earlier one.
func withoutRepeats(rows []qmdb.FlushRow) []qmdb.FlushRow {
	out, seen := []qmdb.FlushRow{}, map[string]bool{}
	for _, r := range rows {
		if r.Del && r.Table == qmdb.EntryPackTable {
			if seen[string(r.Key)] {
				continue
			}
			seen[string(r.Key)] = true
		}
		out = append(out, r)
	}
	return out
}

// TestCaptureWorkersSameRowsOnDisk: with N42_QMDB_CAPTURE_WORKERS a chain of
// random blocks leaves the serial capture's row buffer, undo record and rows
// of every table, block by block, over failed captures, reverted blocks and
// reopened databases. With N42_QMDB_PACK_DEL_ONCE the buffer lacks the
// repeated pack deletes and nothing else, and the tables are the same.
func TestCaptureWorkersSameRowsOnDisk(t *testing.T) {
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })

	sizes := []int{5000, 0, 3, 7000, 1100, 6000, 9000, 12, 8000, 4000, 7000, 9000}
	if testing.Short() {
		sizes = sizes[:7]
	}
	workers := []int{0, 2, 8, 64, 0, 8}
	once := []bool{false, false, false, false, true, true}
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
				known, total, repeats := map[int]bool{}, map[string]int{}, 0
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
						got, buf := n.applyCaptured(t, workers[i], once[i], maps.Clone(accts), fail)
						if i == 0 {
							root, rows, stored = got, buf, n.rows(t)
							continue
						}
						if got != root || !bytes.Equal(n.last.Marshal(), nodes[0].last.Marshal()) {
							t.Fatalf("block %d, %d workers: root or undo record differs", b, workers[i])
						}
						want := rows
						if once[i] {
							want = withoutRepeats(rows)
							repeats += len(rows) - len(want)
						}
						if !reflect.DeepEqual(buf, want) {
							t.Fatalf("block %d, %d workers: the captured rows differ", b, workers[i])
						}
						if !reflect.DeepEqual(n.rows(t), stored) {
							t.Fatalf("block %d, %d workers: the stored rows differ", b, workers[i])
						}
					}
					if b == 5 || b == 8 { // revert the block and run it again
						for i, n := range nodes {
							restore := qmdb.SetPackDelOnceForTest(once[i])
							if err := n.db.Update(t.Context(), func(tx kv.RwTx) error {
								defer n.rc.SetCold(nil)
								return n.rc.RevertBlock(tx, n.last)
							}); err != nil {
								t.Fatal(err)
							}
							restore()
							if i == 0 {
								stored = n.rows(t)
							} else if !reflect.DeepEqual(n.rows(t), stored) {
								t.Fatalf("block %d, node %d: the stored rows differ after the revert", b, i)
							}
						}
						for i, n := range nodes {
							got, _ := n.applyCaptured(t, workers[i], once[i], maps.Clone(accts), false)
							if i == 0 {
								stored = n.rows(t)
							}
							if got != root || !reflect.DeepEqual(n.rows(t), stored) {
								t.Fatalf("block %d, node %d: the block run again differs", b, i)
							}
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
				if pack != (repeats > 0) {
					t.Fatalf("%d repeated pack deletes left out", repeats)
				}
				if len(total) != 4 {
					t.Fatalf("the blocks lack a kind of change: %v", total)
				}
			})
		}
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
)

// shardSwitches is one setting of the root's worker switches.
type shardSwitches struct{ apply, deact, fold, window, ops int }

func (s shardSwitches) set() (restore func()) {
	a, d, f, p := qmdb.ShardApplyWorkers, qmdb.ShardDeactWorkers, qmdb.ShardFoldWorkers, qmdb.ShardWindowWorkers
	qmdb.ShardApplyWorkers, qmdb.ShardDeactWorkers, qmdb.ShardFoldWorkers, qmdb.ShardWindowWorkers = s.apply, s.deact, s.fold, s.window
	ops := SetRootOpsWorkersForTest(s.ops)
	return func() {
		ops()
		qmdb.ShardApplyWorkers, qmdb.ShardDeactWorkers, qmdb.ShardFoldWorkers, qmdb.ShardWindowWorkers = a, d, f, p
	}
}

// switchNode is a root computer over its own database on disk.
type switchNode struct {
	set  shardSwitches
	dir  string
	db   kv.RwDB
	rc   *QMDBRootComputer
	lag  int
	last *qmdb.BlockUndo
}

func (n *switchNode) open(t *testing.T) {
	t.Helper()
	n.db = mdbx.NewMDBX(log.New()).Path(n.dir).MustOpen()
	defer n.set.set()()
	n.rc = NewQMDBRootComputer()
	n.rc.EnableUndoRecording()
	n.rc.SetEvictLag(n.lag)
	if err := n.db.Update(t.Context(), func(tx kv.RwTx) error {
		n.rc.SetCold(tx)
		defer n.rc.SetCold(nil)
		n.rc.t.SetIndex(qmdb.NewIndexFor(n.rc.t, 0))
		return n.rc.LoadFrom(tx)
	}); err != nil {
		t.Fatal(err)
	}
}

func (n *switchNode) apply(t *testing.T, accts map[types.Address]*account.StateAccount) types.Hash {
	t.Helper()
	defer n.set.set()()
	undo, root := rlApplyBlock(t, n.db, n.rc, accts)
	n.last = undo
	return root
}

// rows returns every row of every table.
func (n *switchNode) rows(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if err := n.db.View(t.Context(), func(tx kv.Tx) error {
		for table := range modules.N42TableCfg {
			if err := tx.ForEach(table, nil, func(k, v []byte) error {
				out[fmt.Sprintf("%s/%x", table, k)] = bytes.Clone(v)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// switchBlock is a block of n accounts of a space of keys: new, changed and
// deleted ones, and deleted ones that come back.
func switchBlock(rng *rand.Rand, n, space int, known map[int]bool) (map[types.Address]*account.StateAccount, map[string]int) {
	m := make(map[types.Address]*account.StateAccount, n)
	kinds := map[string]int{}
	for len(m) < n {
		k := rng.Intn(space)
		a := types.Address{1, byte(k >> 16), byte(k >> 8), byte(k)}
		if _, twice := m[a]; twice {
			continue
		}
		live, seen := known[k]
		if live && rng.Intn(5) == 0 {
			m[a], known[k] = nil, false
			kinds["deleted"]++
			continue
		}
		switch {
		case !seen:
			kinds["new"]++
		case live:
			kinds["changed"]++
		default:
			kinds["re-created"]++
		}
		s := &account.StateAccount{Initialised: true, CodeHash: emptyCodeHashForTest, Nonce: rng.Uint64() >> uint(rng.Intn(64))}
		s.Balance.SetUint64(rng.Uint64())
		m[a], known[k] = s, true
	}
	return m, kinds
}

// TestRootSwitchesSameRowsOnDisk: a chain of random blocks gives the serial
// path's root, undo record and stored rows, block by block, under every
// worker switch, on databases on disk that are closed and opened on the way.
func TestRootSwitchesSameRowsOnDisk(t *testing.T) {
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })

	sizes := []int{5000, 0, 3, 7000, 1, 1100, 0, 0, 6000, 9000, 2500, 12, 8000, 4000, 1500, 7000, 3000, 9000}
	if testing.Short() {
		sizes = sizes[:9]
	}
	settings := []shardSwitches{
		{apply: 8, deact: 16, fold: 0, window: 0, ops: 16},
		{apply: 8, deact: 0, fold: 16, window: 0, ops: 0},
		{apply: 8, deact: 0, fold: 0, window: 16, ops: 0},
		{apply: 16, deact: 16, fold: 16, window: 16, ops: 16},
		{apply: 3, deact: 2, fold: 2, window: 2, ops: 2},
		{apply: 16, deact: 64, fold: 64, window: 64, ops: 64},
	}
	for _, lag := range []int{0, 2} {
		t.Run(fmt.Sprintf("lag%d", lag), func(t *testing.T) {
			rng := rand.New(rand.NewSource(int64(41 + lag)))
			nodes := []*switchNode{{lag: lag}}
			for _, s := range settings {
				nodes = append(nodes, &switchNode{lag: lag, set: s})
			}
			for i, n := range nodes {
				n.dir = filepath.Join(t.TempDir(), fmt.Sprint(i))
				n.open(t)
				defer func() { n.db.Close() }()
			}
			known, total := map[int]bool{}, map[string]int{}
			for b, size := range sizes {
				accts, kinds := switchBlock(rng, size, 20_000, known)
				for k, v := range kinds {
					total[k] += v
				}
				var root types.Hash
				var rows map[string][]byte
				for i, n := range nodes {
					got := n.apply(t, maps.Clone(accts))
					if i == 0 {
						root, rows = got, n.rows(t)
						continue
					}
					if got != root {
						t.Fatalf("block %d, %+v: root %x, serial %x", b, n.set, got[:8], root[:8])
					}
					if !bytes.Equal(n.last.Marshal(), nodes[0].last.Marshal()) {
						t.Fatalf("block %d, %+v: undo records differ", b, n.set)
					}
					if have := n.rows(t); !reflect.DeepEqual(have, rows) {
						t.Fatalf("block %d, %+v: %d stored rows, serial %d, or their contents differ", b, n.set, len(have), len(rows))
					}
				}
				if b%6 == 5 {
					for _, n := range nodes {
						n.db.Close()
						n.open(t)
						if got := n.rc.Root(); got != root {
							t.Fatalf("block %d, %+v: root %x after opening the database again, want %x", b, n.set, got[:8], root[:8])
						}
					}
				}
			}
			for _, k := range slices.Sorted(maps.Keys(total)) {
				t.Logf("%s: %d", k, total[k])
			}
			if len(total) != 4 {
				t.Fatalf("the blocks lack a kind of change: %v", total)
			}
		})
	}
}

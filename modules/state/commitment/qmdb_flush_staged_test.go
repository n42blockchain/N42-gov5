// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
)

// stagedRows captures a flush, as the ordered writer does.
type stagedRows struct {
	rows []stagedRow
}

type stagedRow struct {
	table      string
	key, value []byte
}

func (b *stagedRows) Put(table string, k, v []byte) error {
	b.rows = append(b.rows, stagedRow{table, bytes.Clone(k), bytes.Clone(v)})
	return nil
}

func (b *stagedRows) Delete(table string, k []byte) error {
	b.rows = append(b.rows, stagedRow{table, bytes.Clone(k), nil})
	return nil
}

func (b *stagedRows) leaves() (n int) {
	for _, r := range b.rows {
		if r.table == qmdb.LeavesTable {
			n++
		}
	}
	return n
}

func (b *stagedRows) replay(t *testing.T, tx kv.RwTx) {
	t.Helper()
	for _, r := range b.rows {
		if r.value == nil {
			require.NoError(t, tx.Delete(r.table, r.key))
		} else {
			require.NoError(t, tx.Put(r.table, r.key, r.value))
		}
	}
}

// qmdbRows returns every row of the QMDB tables a flush writes.
func qmdbRows(t *testing.T, db kv.RoDB) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		for _, table := range []string{qmdb.EntryTable, qmdb.TwigTable, qmdb.LeavesTable, qmdb.MetaTable} {
			c, err := tx.Cursor(table)
			if err != nil {
				return err
			}
			for k, v, err := c.First(); k != nil; k, v, err = c.Next() {
				if err != nil {
					return err
				}
				out[table+string(k)] = string(v)
			}
			c.Close()
		}
		return nil
	}))
	return out
}

// TestQMDBStagedFlushMatchesSeparateCommits drives two computers through the
// ordered writer's schedule -- each block's root before the write below it is
// adopted -- one committing every block by itself, the other committing
// blocks two by two through StartFlushToStaged with a third block's root
// computed before the shared commit. After every commit both reach, the
// stores hold the same rows (entries with their dead-row reclaims, twigs,
// leaves, meta) and the roots agree; a reload of the paired store gives that
// root. The second flush of a pair does not write the first one's sealed
// leaf blobs again.
func TestQMDBStagedFlushMatchesSeparateCommits(t *testing.T) {
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })

	for _, lag := range []int{0, 3} {
		for _, set := range []string{"", "1"} {
			t.Run(fmt.Sprintf("lag%d/set%s", lag, set), func(t *testing.T) {
				defer qmdb.SetFlushTwigSetForTest(set)()
				// Every block rewrites half of what the one below wrote and a
				// spread of old accounts, so slots of every age die.
				mk := func(n int) map[types.Address]*account.StateAccount {
					accts := map[types.Address]*account.StateAccount{}
					for i := 0; i < 5000; i++ {
						accts[rlAddr(n*2500+i)] = qmAcct(uint64(n+1), uint64(i))
					}
					for i := 0; i < n*2500; i += 37 {
						accts[rlAddr(i)] = qmAcct(uint64(n+1), uint64(7*i))
					}
					return accts
				}
				type side struct {
					db kv.RwDB
					rc *QMDBRootComputer
				}
				open := func() side {
					s := side{db: memdb.NewTestDB(t), rc: NewQMDBRootComputer()}
					s.rc.SetEvictLag(lag)
					s.rc.EnableUndoRecording()
					return s
				}
				root := func(s side, n int) types.Hash {
					tx, err := s.db.BeginRo(context.Background())
					require.NoError(t, err)
					defer tx.Rollback()
					s.rc.SetCold(tx)
					r, err := s.rc.ComputeRoot(mk(n), nil)
					require.NoError(t, err)
					s.rc.TakeUndo()
					return r
				}
				commit := func(s side, bufs ...*stagedRows) {
					require.NoError(t, s.db.Update(context.Background(), func(tx kv.RwTx) error {
						for _, b := range bufs {
							b.replay(t, tx)
						}
						return nil
					}))
				}
				capture := func(s side, staged, evict bool) *stagedRows {
					b := &stagedRows{}
					var c *FlushCapture
					if staged {
						c = s.rc.StartFlushToStaged(b)
					} else {
						c = s.rc.StartFlushTo(b, evict)
					}
					_, err := c.Wait()
					require.NoError(t, err)
					return b
				}

				single, paired := open(), open()
				const blocks = 13
				roots := make([]types.Hash, blocks+1)
				rowsAt := make([]map[string]string, blocks+1)
				leavesAt := make([]int, blocks+1)
				var inflight *stagedRows
				for n := 0; n <= blocks; n++ {
					// Block n's root, then the join of n-1, then n's capture.
					roots[n] = root(single, n)
					if inflight != nil {
						commit(single, inflight)
						rowsAt[n-1] = qmdbRows(t, single.db)
						single.rc.CommitFlushed()
					}
					inflight = capture(single, false, n > 0)
					leavesAt[n] = inflight.leaves()
				}

				var bufs []*stagedRows
				last := -1 // the last block of the write in flight
				for n := 0; n <= blocks; n++ {
					require.Equal(t, roots[n], root(paired, n), "root of block %d", n)
					if len(bufs) == 1 && n%3 != 0 {
						b := capture(paired, true, false)
						require.LessOrEqual(t, b.leaves(), leavesAt[n], "block %d writes sealed leaves again", n)
						bufs = append(bufs, b)
						last = n
						continue
					}
					if len(bufs) > 0 {
						commit(paired, bufs...)
						require.Equal(t, rowsAt[last], qmdbRows(t, paired.db), "rows after block %d", last)
						paired.rc.CommitFlushed()
					}
					bufs = []*stagedRows{capture(paired, false, n > 0)}
					last = n
				}
				re := NewQMDBRootComputer()
				tx, err := paired.db.BeginRo(context.Background())
				require.NoError(t, err)
				defer tx.Rollback()
				re.SetCold(tx)
				require.NoError(t, re.LoadFrom(tx))
				require.Contains(t, roots, re.Root())
			})
		}
	}
}

// TestQMDBStagedFlushAborts: the abort of a shared transaction undoes both
// flushes -- after a reload the same blocks commit to the same rows -- and a
// staged flush without one to extend is refused.
func TestQMDBStagedFlushAborts(t *testing.T) {
	prevCfg := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })

	db := memdb.NewTestDB(t)
	rc := NewQMDBRootComputer()
	rc.EnableUndoRecording()
	_, err := rc.StartFlushToStaged(&stagedRows{}).Wait()
	require.Error(t, err)

	mk := func(base, n int, nonce uint64) map[types.Address]*account.StateAccount {
		accts := map[types.Address]*account.StateAccount{}
		for i := 0; i < n; i++ {
			accts[rlAddr(base+i)] = qmAcct(nonce, uint64(base+i))
		}
		return accts
	}
	_, base := rlApplyBlock(t, db, rc, mk(0, 3000, 1))
	apply := func() (types.Hash, []*stagedRows) {
		tx, err := db.BeginRo(context.Background())
		require.NoError(t, err)
		defer tx.Rollback()
		rc.SetCold(tx)
		a, b := &stagedRows{}, &stagedRows{}
		_, err = rc.ComputeRoot(mk(1000, 2500, 2), nil)
		require.NoError(t, err)
		_, err = rc.StartFlushTo(a, false).Wait()
		require.NoError(t, err)
		r, err := rc.ComputeRoot(mk(500, 2500, 3), nil)
		require.NoError(t, err)
		_, err = rc.StartFlushToStaged(b).Wait()
		require.NoError(t, err)
		return r, []*stagedRows{a, b}
	}
	before := rc.FlushedThrough()
	want, rows := apply()
	rc.AbortFlushed()
	require.Equal(t, before, rc.FlushedThrough())
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		rc.SetCold(tx)
		defer rc.SetCold(nil)
		return rc.LoadFrom(tx)
	}))
	require.Equal(t, base, rc.Root())
	got, rows2 := apply()
	require.Equal(t, want, got)
	require.Equal(t, rows[0].rows, rows2[0].rows)
	require.Equal(t, rows[1].rows, rows2[1].rows)
	next := rc.NextSlot()
	rc.CommitFlushed()
	require.Equal(t, next, rc.FlushedThrough())
}

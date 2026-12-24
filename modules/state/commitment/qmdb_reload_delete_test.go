// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"errors"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// seenIndex counts the lookups that reach it, so a test can tell whether the
// builder's tree still uses it: a full rebuild installs a new index.
type seenIndex struct {
	qmdb.IterableIndex
	gets int
}

func (s *seenIndex) Get(k qmdb.Hash) (uint64, bool) { s.gets++; return s.IterableIndex.Get(k) }

type delChain struct {
	t       *testing.T
	db      kv.RwDB
	live    *QMDBRootComputer
	builder *QMDBRootComputer
	index   *seenIndex // the builder's index
	head    uint64
}

type delAccts = map[types.Address]*account.StateAccount

func newDelChain(t *testing.T) *delChain {
	prev := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	c := &delChain{t: t, db: memdb.NewTestDB(t), live: NewQMDBRootComputer()}
	c.live.EnableUndoRecording()
	for b := range 4 { // 4800 slots, so the first twigs are sealed
		accts := delAccts{}
		for i := range 1200 {
			accts[rlAddr(b*1200+i)] = qmAcct(1, uint64(1+i))
		}
		c.block(accts)
	}
	c.builder = NewQMDBRootComputer()
	c.builder.EnableUndoRecording()
	c.index = &seenIndex{IterableIndex: qmdb.NewMapIndex().(qmdb.IterableIndex)}
	c.builder.t.SetIndex(c.index)
	c.view(func(tx kv.Tx) {
		if err := c.builder.t.LoadFrom(tx); err != nil {
			t.Fatal(err)
		}
		c.builder.afterReload(tx, "test", time.Now())
	})
	return c
}

func (c *delChain) view(fn func(kv.Tx)) {
	c.t.Helper()
	tx, err := c.db.BeginRo(c.t.Context())
	if err != nil {
		c.t.Fatal(err)
	}
	defer tx.Rollback()
	if c.builder != nil {
		c.builder.SetCold(tx)
		defer c.builder.SetCold(nil)
	}
	fn(tx)
}

func (c *delChain) block(accts delAccts) *qmdb.BlockUndo {
	c.t.Helper()
	undo, _ := rlApplyBlock(c.t, c.db, c.live, accts)
	c.head++
	c.writeUndo(undo)
	return undo
}

func (c *delChain) writeUndo(undo *qmdb.BlockUndo) {
	c.t.Helper()
	if err := c.db.Update(c.t.Context(), func(tx kv.RwTx) error {
		if err := rawdb.WriteQMDBUndo(tx, c.head, undo); err != nil {
			return err
		}
		return rawdb.WriteQMDBApplied(tx, c.head, types.Hash{byte(c.head)})
	}); err != nil {
		c.t.Fatal(err)
	}
}

// reload loads the builder's tree and reports whether that took a full rebuild.
func (c *delChain) reload() (rebuilt bool) {
	c.t.Helper()
	c.view(func(tx kv.Tx) {
		if err := c.builder.ReloadForBuild(tx); err != nil {
			c.t.Fatal(err)
		}
		if got, want := c.builder.Root(), c.live.Root(); got != want {
			c.t.Fatalf("builder root %x, live root %x", got[:6], want[:6])
		}
	})
	before := c.index.gets
	c.builder.t.IndexLookup(qmdb.Hash{})
	return c.index.gets == before
}

// matches reports whether every mapping equals an independent full rebuild.
func (c *delChain) matches() (ok bool) {
	c.t.Helper()
	c.view(func(tx kv.Tx) {
		ok = c.builder.verifyReload(tx, "test", 0)
	})
	return ok
}

// buildBoth computes the root of one more block on both trees.
func (c *delChain) buildBoth(accts delAccts) (builder, live types.Hash) {
	c.t.Helper()
	c.view(func(tx kv.Tx) {
		var err error
		if builder, err = c.builder.ComputeRoot(accts, nil); err != nil {
			c.t.Fatal(err)
		}
		c.live.SetCold(tx)
		defer c.live.SetCold(nil)
		if live, err = c.live.ComputeRoot(accts, nil); err != nil {
			c.t.Fatal(err)
		}
	})
	return builder, live
}

func delKey(i int) qmdb.Hash { return qmdb.Hash(AccountKeyHash(rlAddr(i))) }

// TestReloadForBuildFollowsDeletedKeys: a block that deletes keys costs the
// builder no full rebuild, and its next root is the live one.
func TestReloadForBuildFollowsDeletedKeys(t *testing.T) {
	c := newDelChain(t)
	c.block(delAccts{rlAddr(3): nil, rlAddr(700): nil, rlAddr(9000): qmAcct(1, 5)})
	c.block(delAccts{rlAddr(700): qmAcct(2, 7), rlAddr(701): qmAcct(2, 7)})
	c.block(delAccts{rlAddr(700): nil, rlAddr(701): nil, rlAddr(9001): qmAcct(1, 5)})
	if c.reload() {
		t.Fatal("the deletes cost a full rebuild")
	}
	if !c.matches() {
		t.Fatal("the index differs from an independent rebuild")
	}
	if b, l := c.buildBoth(delAccts{rlAddr(3): qmAcct(4, 4), rlAddr(700): qmAcct(4, 4), rlAddr(5): nil}); b != l {
		t.Fatalf("next block: builder root %x, live root %x", b[:6], l[:6])
	}
}

// TestReloadForBuildWrongIndex puts a wrong entry into the builder's index.
// A wrong number of keys is found by the reload, which rebuilds the index. An
// entry with an older slot of its key is not: root and count are right. A block
// that writes this key then gets another root than the live tree computes, and
// the leader's own write refuses it
// (TestLeaderWriteRefusesARootTheLiveTreeDoesNotReproduce).
func TestReloadForBuildWrongIndex(t *testing.T) {
	t.Run("deleted key left in", func(t *testing.T) {
		c := newDelChain(t)
		undo := *c.block(delAccts{rlAddr(3): nil, rlAddr(4): nil, rlAddr(9000): qmAcct(1, 5)})
		for i, e := range undo.Entries { // the record does not name the first key
			if e.KeyHash == delKey(3) {
				undo.Entries = append(append([]qmdb.UndoEntry{}, undo.Entries[:i]...), undo.Entries[i+1:]...)
				break
			}
		}
		c.writeUndo(&undo)
		if !c.reload() {
			t.Fatal("no full rebuild")
		}
		if !c.matches() {
			t.Fatal("wrong index after the rebuild")
		}
	})
	t.Run("live key removed", func(t *testing.T) {
		c := newDelChain(t)
		c.block(delAccts{rlAddr(9000): qmAcct(1, 5)})
		c.index.Delete(delKey(10))
		if !c.reload() {
			t.Fatal("no full rebuild")
		}
		if !c.matches() {
			t.Fatal("wrong index after the rebuild")
		}
	})
	t.Run("older slot", func(t *testing.T) {
		c := newDelChain(t)
		old, ok := c.index.Get(delKey(10))
		if !ok {
			t.Fatal("no key")
		}
		c.block(delAccts{rlAddr(10): qmAcct(2, 5)})
		if c.reload() {
			t.Fatal("an overwrite cost a full rebuild")
		}
		c.index.Put(delKey(10), old)
		c.block(delAccts{rlAddr(9000): qmAcct(1, 5)})
		if c.reload() {
			t.Fatal("the reload found it: update the comment")
		}
		if c.matches() {
			t.Fatal("the index is not wrong")
		}
		if b, l := c.buildBoth(delAccts{rlAddr(10): qmAcct(3, 5)}); b == l {
			t.Fatal("the wrong slot does not show in the root")
		}
	})
}

// failingGetter fails every read of one table.
type failingGetter struct {
	kv.Tx
	table string
}

var errTestRead = errors.New("test: read failed")

func (g failingGetter) GetOne(table string, key []byte) ([]byte, error) {
	if table == g.table {
		return nil, errTestRead
	}
	return g.Tx.GetOne(table, key)
}

// TestReloadForBuildFailedRebuildIsNotTrusted: when the last fallback fails as
// well, the index is empty or half filled. The next reload starts from an
// untrusted index and is exact.
func TestReloadForBuildFailedRebuildIsNotTrusted(t *testing.T) {
	c := newDelChain(t)
	c.block(delAccts{rlAddr(3): nil, rlAddr(9000): qmAcct(1, 5)})
	c.view(func(tx kv.Tx) {
		if err := c.builder.ReloadForBuild(failingGetter{Tx: tx, table: qmdb.TwigTable}); !errors.Is(err, errTestRead) {
			t.Fatalf("reload over a failing store: %v", err)
		}
	})
	if c.builder.indexTrusted != 0 {
		t.Fatalf("the index is trusted below slot %d after a failed rebuild", c.builder.indexTrusted)
	}
	c.reload()
	if !c.matches() {
		t.Fatal("wrong index after the next reload")
	}
}

// panickingGetter panics at the left-th read.
type panickingGetter struct {
	kv.Tx
	left int
}

func (g *panickingGetter) GetOne(table string, key []byte) ([]byte, error) {
	if g.left--; g.left == 0 {
		panic(errTestRead)
	}
	return g.Tx.GetOne(table, key)
}

// TestReloadForBuildAfterAPanic: a panic in ComputeRoot leaves the builder's
// tree half changed, without an undo record. The next reload does not trust its
// index.
func TestReloadForBuildAfterAPanic(t *testing.T) {
	changes := delAccts{}
	for i := range 20 {
		changes[rlAddr(i)] = qmAcct(7, 7)
	}
	panicked := 0
	for left := 1; left <= 25; left += 3 {
		c := newDelChain(t)
		c.view(func(tx kv.Tx) {
			c.builder.SetCold(&panickingGetter{Tx: tx, left: left})
			defer func() {
				if recover() != nil {
					panicked++
				}
			}()
			if _, err := c.builder.ComputeRoot(changes, nil); err != nil {
				t.Fatal(err)
			}
		})
		if err := c.builder.PeelAll(); err != nil {
			t.Fatal(err)
		}
		c.reload()
		if !c.matches() {
			t.Errorf("read %d: wrong index after the next reload", left)
		}
		if b, l := c.buildBoth(changes); b != l {
			t.Errorf("read %d: the next build has root %x, the live tree %x", left, b[:6], l[:6])
		}
	}
	if panicked == 0 {
		t.Fatal("nothing panicked")
	}
}

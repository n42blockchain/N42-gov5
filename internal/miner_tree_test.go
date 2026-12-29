// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"strings"
	"testing"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// builderChain is a chain of applied blocks with a builder's tree beside it.
type builderChain struct {
	*histProofChain
	t  *testing.T
	bc *BlockChain
}

func newBuilderChain(t *testing.T, n, window uint64) *builderChain {
	t.Helper()
	c := &builderChain{histProofChain: newHistProofChain(t, n, window), t: t}
	c.bc = &BlockChain{ChainDB: c.db, ctx: context.Background(), qmdbEnabled: true, qmdbRootComputer: c.rc,
		qmdbHistoryRequested: true, chainConfig: &params.ChainConfig{}, engine: transferTestEngine{}}
	c.bc.blockCache = newBlockLRU(4, 4, 0, 1)
	c.bc.tdCache, _ = lru.New[types.Hash, *uint256.Int](4)
	c.bc.futureBlocks, _ = lru.New[types.Hash, *block.Block](4)
	c.view(func(tx kv.Tx) {
		if err := c.bc.PrewarmMinerRootComputer(tx); err != nil {
			t.Fatal(err)
		}
	})
	return c
}

func (c *builderChain) view(fn func(kv.Tx)) {
	c.t.Helper()
	if err := c.db.View(context.Background(), func(tx kv.Tx) error { fn(tx); return nil }); err != nil {
		c.t.Fatal(err)
	}
}

func (c *builderChain) hashAt(h uint64) (out types.Hash) {
	c.t.Helper()
	c.view(func(tx kv.Tx) {
		var err error
		if out, err = rawdb.ReadCanonicalHash(tx, h); err != nil {
			c.t.Fatal(err)
		}
	})
	return out
}

// apply writes block h onto parent. It changes keys accounts from first on.
func (c *builderChain) apply(h uint64, parent types.Hash, first, keys int, nonce uint64) (types.Hash, error) {
	changes := map[types.Address]*account.StateAccount{}
	for i := range keys {
		a := account.NewAccount()
		a.Nonce = nonce
		changes[histAddr(first+i)] = &a
	}
	return c.applyChanges(h, parent, changes)
}

func (c *builderChain) applyChanges(h uint64, parent types.Hash, changes map[types.Address]*account.StateAccount) (types.Hash, error) {
	var hash types.Hash
	if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
		c.rc.SetCold(tx)
		defer c.rc.SetCold(nil)
		root, err := c.rc.ComputeRoot(changes, nil)
		if err != nil {
			return err
		}
		if _, err := c.rc.FlushTo(tx); err != nil {
			return err
		}
		undo := c.rc.LastUndo()
		if err := rawdb.WriteQMDBUndo(tx, h, undo); err != nil {
			return err
		}
		if err := c.rc.RecordBlockHistory(tx, h, undo); err != nil {
			return err
		}
		hdr := &block.Header{Number: uint256.NewInt(h), Difficulty: uint256.NewInt(1), Root: root, ParentHash: parent}
		rawdb.WriteHeader(tx, hdr)
		hash = hdr.Hash()
		if err := rawdb.WriteCanonicalHash(tx, hash, h); err != nil {
			return err
		}
		return rawdb.WriteQMDBApplied(tx, h, hash)
	}); err != nil {
		return hash, err
	}
	c.rc.CommitFlushed()
	c.rc.EvictFlushed()
	c.rc.TakeUndo()
	return hash, nil
}

// build loads the builder's tree in tx and compares its root with the applied
// block's.
func (c *builderChain) build(tx kv.Tx) error {
	n, hash, _, err := rawdb.ReadQMDBApplied(tx)
	if err != nil {
		return err
	}
	_, err = c.bc.NewMinerRootComputer(tx, rawdb.ReadHeader(tx, hash, n).Root)
	return err
}

// reference returns an independently built index of tx's store.
func (c *builderChain) reference(tx kv.Tx) *qmdb.Tree {
	c.t.Helper()
	ref := qmdb.New()
	ref.SetIndex(qmdb.NewMapIndex())
	ref.SetCold(qmdb.ColdReaderFromGetter(tx))
	ref.SetLeafStore(qmdb.LeafStoreFromGetter(tx))
	if err := ref.LoadFrom(tx); err != nil {
		c.t.Fatal(err)
	}
	return ref
}

func (c *builderChain) indexExact(tx kv.Tx) bool {
	c.t.Helper()
	ref, tree := c.reference(tx), c.bc.minerRC.Tree()
	same := ref.LiveCount() == tree.LiveCount()
	if !ref.IndexRange(func(k qmdb.Hash, slot uint64) bool {
		got, ok := tree.IndexLookup(k)
		same = same && ok && got == slot
		return same
	}) && same {
		c.t.Fatal("the reference index cannot be enumerated")
	}
	return same
}

func (c *builderChain) applied() (n uint64, hash types.Hash, ok bool) {
	c.t.Helper()
	c.view(func(tx kv.Tx) {
		var err error
		if n, hash, ok, err = rawdb.ReadQMDBApplied(tx); err != nil {
			c.t.Fatal(err)
		}
	})
	return
}

// TestRefusedOwnBlockRebuildsTheIndex: an index entry with an older slot of its
// key passes the reload. The leader's write refuses the block that hits it; the
// next build rebuilds the index and its block is written.
func TestRefusedOwnBlockRebuildsTheIndex(t *testing.T) {
	const n = 10
	c := newBuilderChain(t, n, 8)
	parent := c.hashAt(n)
	if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteTd(tx, parent, n, uint256.NewInt(1))
	}); err != nil {
		t.Fatal(err)
	}
	var addr types.Address
	c.view(func(tx kv.Tx) {
		undo, err := rawdb.ReadQMDBUndo(tx, n)
		if err != nil || undo == nil {
			t.Fatalf("undo: %v %v", undo, err)
		}
		wrong, ref := qmdb.NewMapIndex(), c.reference(tx)
		ref.IndexRange(func(k qmdb.Hash, slot uint64) bool { wrong.Put(k, slot); return true })
		for i := range 200 {
			key := qmdb.Hash(commitment.AccountKeyHash(histAddr(i)))
			for _, e := range undo.Entries {
				if _, live := ref.IndexLookup(key); live && e.KeyHash == key && addr == (types.Address{}) {
					addr = histAddr(i)
					wrong.Put(key, e.Slot)
				}
			}
		}
		if addr == (types.Address{}) {
			t.Fatal("no key was overwritten in the last block")
		}
		c.bc.minerRC.Tree().SetIndex(wrong)
	})
	write := func(nonce uint64) error {
		_, err := c.write(addr, nonce)
		return err
	}
	if err := write(500); err == nil || !strings.Contains(err.Error(), "does not reproduce sealed root") {
		t.Fatalf("first block: %v", err)
	}
	if err := write(501); err != nil {
		t.Fatalf("second block: %v", err)
	}
	if n, _, _ := c.applied(); n != 11 {
		t.Fatalf("applied head %d", n)
	}
}

// write builds a block on the applied head that sets addr's nonce, and writes it
// as the leader does. It reports whether the build rebuilt the index.
func (c *builderChain) write(addr types.Address, nonce uint64) (rebuilt bool, err error) {
	c.t.Helper()
	n, parent, _ := c.applied()
	if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteTd(tx, parent, n, uint256.NewInt(1))
	}); err != nil {
		c.t.Fatal(err)
	}
	tx, err := c.db.BeginRo(context.Background())
	if err != nil {
		c.t.Fatal(err)
	}
	defer tx.Rollback()
	builder, err := c.bc.NewMinerRootComputer(tx, c.rc.Root())
	if err != nil {
		c.t.Fatal(err)
	}
	rebuilt = c.bc.minerRC.IndexRebuilt()
	ibs := state.New(state.NewPlainStateReader(tx))
	ibs.SetRootComputer(builder)
	ibs.BeginWriteSnapshot()
	ibs.BeginWriteCodes()
	ibs.SetNonce(addr, nonce)
	blk := block.NewBlock(&block.Header{Number: uint256.NewInt(n + 1), ParentHash: parent, Difficulty: uint256.NewInt(1),
		Root: ibs.IntermediateRoot(), BaseFee: uint256.NewInt(0)}, nil)
	return rebuilt, c.bc.WriteBlockWithState(blk, nil, ibs, nil)
}

// swapEntry gives tree the index of the store, with a's entry at b's slot.
func (c *builderChain) swapEntry(tree *qmdb.Tree, a, b types.Address) {
	c.t.Helper()
	c.view(func(tx kv.Tx) {
		index := qmdb.NewMapIndex()
		c.reference(tx).IndexRange(func(k qmdb.Hash, slot uint64) bool { index.Put(k, slot); return true })
		slot, ok := index.Get(qmdb.Hash(commitment.AccountKeyHash(b)))
		if !ok {
			c.t.Fatal("no such account")
		}
		index.Put(qmdb.Hash(commitment.AccountKeyHash(a)), slot)
		tree.SetIndex(index)
	})
}

// writes is write with the expected outcome.
func (c *builderChain) writes(name string, addr types.Address, nonce uint64, wantRebuilt, wantRefused bool) {
	c.t.Helper()
	rebuilt, err := c.write(addr, nonce)
	if refused := err != nil && strings.Contains(err.Error(), "does not reproduce sealed root"); refused != wantRefused || (!refused && err != nil) {
		c.t.Fatalf("%s: %v", name, err)
	}
	if rebuilt != wantRebuilt {
		c.t.Fatalf("%s: index rebuilt %v, want %v", name, rebuilt, wantRebuilt)
	}
}

// TestRefusedOwnBlockAfterARebuild: the live tree is wrong, not the builder's.
// The first refused block costs one full rebuild, the following ones none, on
// later heads neither. Once an own block is written, a refused block has its
// rebuild again.
func TestRefusedOwnBlockAfterARebuild(t *testing.T) {
	c := newBuilderChain(t, 10, 8)
	parent, err := c.apply(11, c.hashAt(10), 0, 200, 99) // every key is live
	if err != nil {
		t.Fatal(err)
	}
	bad, other, good := histAddr(1), histAddr(2), histAddr(3)
	c.swapEntry(c.rc.Tree(), bad, other)
	c.writes("first refused block", bad, 500, false, true)
	c.writes("after one refusal", bad, 501, true, true)
	c.writes("after the rebuild", bad, 502, false, true)
	c.writes("and once more", bad, 503, false, true)
	if _, err := c.apply(12, parent, 50, 5, 100); err != nil {
		t.Fatal(err)
	}
	c.writes("on the next head", bad, 504, false, true)
	c.writes("on the next head again", bad, 505, false, true)

	c.writes("another account", good, 600, false, false)
	c.swapEntry(c.rc.Tree(), bad, bad) // the live tree is right again
	c.swapEntry(c.bc.minerRC.Tree(), bad, other)
	c.writes("a wrong builder index", bad, 700, false, true)
	c.writes("rebuilt", bad, 701, true, false)
}

// TestRefusedOwnBlockWhenTheRebuildTakesTooLong: the live tree is wrong, and
// each rebuild outlasts its view. Its block is not written, the head moves on,
// and the next own block comes from an incremental load. One rebuild in all.
func TestRefusedOwnBlockWhenTheRebuildTakesTooLong(t *testing.T) {
	c := newBuilderChain(t, 10, 8)
	head, err := c.apply(11, c.hashAt(10), 0, 200, 99) // every key is live
	if err != nil {
		t.Fatal(err)
	}
	bad := histAddr(1)
	c.swapEntry(c.rc.Tree(), bad, histAddr(2))
	rebuilds := 0
	for i := range uint64(6) {
		c.writes("refused block", bad, 500+i, false, true)
		c.view(func(tx kv.Tx) {
			if err := c.build(tx); err != nil {
				t.Fatal(err)
			}
		})
		if c.bc.minerRC.IndexRebuilt() {
			rebuilds++
		}
		if head, err = c.apply(12+i, head, 50, 5, 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	if rebuilds != 1 {
		t.Fatalf("%d full rebuilds for 6 refused blocks, want 1", rebuilds)
	}
}

// TestRefusedOwnBlocksHaveARebuildAfterAPause: a rebuild did not help because the
// live tree was wrong. That tree is right again, but now the builder's index is
// wrong on a key that every own block writes. The next rebuild comes after the
// pause, and own blocks are written again.
func TestRefusedOwnBlocksHaveARebuildAfterAPause(t *testing.T) {
	c := newBuilderChain(t, 10, 8)
	if _, err := c.apply(11, c.hashAt(10), 0, 200, 99); err != nil { // every key is live
		t.Fatal(err)
	}
	bad, other := histAddr(1), histAddr(2)
	c.swapEntry(c.rc.Tree(), bad, other)
	c.writes("first refused block", bad, 500, false, true)
	c.writes("after one refusal", bad, 501, true, true)
	c.swapEntry(c.rc.Tree(), bad, bad)
	if err := c.bc.minerRC.PeelAll(); err != nil { // else the next build's peel mends the entry
		t.Fatal(err)
	}
	c.swapEntry(c.bc.minerRC.Tree(), bad, other)
	for i := range uint64(4) {
		c.writes("within the pause", bad, 600+i, false, true)
	}
	past := c.bc.minerRebuiltFor.Load().Add(-minerRebuildPause)
	c.bc.minerRebuiltFor.Store(&past)
	c.writes("after the pause", bad, 700, true, false)
	if c.bc.minerRebuiltFor.Load() != nil {
		t.Fatal("a written own block did not end the pause")
	}
}

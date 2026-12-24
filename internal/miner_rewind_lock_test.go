// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

// TestImportDoesNotWaitForTheBuilder: the builder holds its lock for as long as
// it loads its tree, up to a full rebuild of the index. An import runs under
// the chain lock, and votes wait for it, so neither a plain import nor a branch
// switch may wait for the builder.
func TestImportDoesNotWaitForTheBuilder(t *testing.T) {
	const n = 10
	c := newBuilderChain(t, n, 8)
	for _, s := range []struct {
		name   string
		number uint64
	}{{"plain import on the applied head", n + 1}, {"branch switch over two blocks", n - 1}} {
		parent := c.hashAt(s.number - 1)
		c.bc.minerRCMu.Lock() // a build is loading
		done := make(chan error, 1)
		go func() { done <- c.bc.unwindForReimport(s.number, parent, true) }()
		var err error
		select {
		case err = <-done:
			c.bc.minerRCMu.Unlock()
		case <-time.After(5 * time.Second):
			c.bc.minerRCMu.Unlock()
			<-done
			t.Fatalf("%s waited for the builder", s.name)
		}
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
	}
	// The next build takes the switch over.
	c.view(func(tx kv.Tx) {
		if err := c.build(tx); err != nil {
			t.Fatal(err)
		}
		if !c.indexExact(tx) {
			t.Fatal("wrong index after the switch")
		}
	})
	if len(c.bc.minerPendingUndo) != 0 {
		t.Fatalf("%d records left", len(c.bc.minerPendingUndo))
	}
}

// TestBuilderWithAnOldSnapshotMissesAnUnwind: a build whose snapshot predates
// the unwind consumes its records and loads the reverted blocks again. Siblings
// of the same size then take their slots, so neither the cursor, the number of
// keys nor the root tells the next build. It must rebuild its index.
func TestBuilderWithAnOldSnapshotMissesAnUnwind(t *testing.T) {
	c := newBuilderChain(t, 8, 8)
	parent, err := c.apply(9, c.hashAt(8), 0, 200, 99) // every key is live
	if err != nil {
		t.Fatal(err)
	}
	h10, err := c.apply(10, parent, 0, 20, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.apply(11, h10, 0, 20, 101); err != nil {
		t.Fatal(err)
	}
	old, err := c.db.BeginRo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer old.Rollback()
	if err := c.build(old); err != nil {
		t.Fatal(err)
	}
	if err := c.bc.unwindForReimport(10, parent, true); err != nil {
		t.Fatal(err)
	}
	if err := c.build(old); err != nil { // consumes the records, loads 10 and 11 again
		t.Fatal(err)
	}
	if h10, err = c.apply(10, parent, 40, 20, 200); err != nil {
		t.Fatal(err)
	}
	h11, err := c.apply(11, h10, 40, 20, 201)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.apply(12, h11, 80, 5, 202); err != nil {
		t.Fatal(err)
	}
	c.view(func(tx kv.Tx) {
		if err := c.build(tx); err != nil {
			t.Fatal(err)
		}
		if !c.indexExact(tx) {
			t.Fatal("the builder kept the reverted blocks in its index")
		}
	})
}

// unreadableMarker fails the reads of the applied marker from the first-th on.
type unreadableMarker struct {
	kv.Tx
	first, reads int
}

func (m *unreadableMarker) GetOne(table string, key []byte) ([]byte, error) {
	if table == modules.DatabaseInfo {
		if m.reads++; m.reads >= m.first {
			return nil, errors.New("test: marker unreadable")
		}
	}
	return m.Tx.GetOne(table, key)
}

// TestBuilderWithAnUnreadableMarker: a build that cannot read which block its
// tree was loaded at does not leave a trusted index. The next build, on a store
// where a sibling took that block's place, has an exact one.
func TestBuilderWithAnUnreadableMarker(t *testing.T) {
	for first := 1; ; first++ {
		c := newBuilderChain(t, 8, 8)
		parent, err := c.apply(9, c.hashAt(8), 0, 200, 99) // every key is live
		if err != nil {
			t.Fatal(err)
		}
		h10, err := c.apply(10, parent, 0, 20, 100)
		if err != nil {
			t.Fatal(err)
		}
		old, err := c.db.BeginRo(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer old.Rollback()
		if err := c.build(old); err != nil {
			t.Fatal(err)
		}
		if err := c.bc.unwindForReimport(10, parent, true); err != nil {
			t.Fatal(err)
		}
		marker := &unreadableMarker{Tx: old, first: first}
		if _, err := c.bc.NewMinerRootComputer(marker, rawdb.ReadHeader(old, h10, 10).Root); err != nil {
			t.Fatal(err)
		}
		if marker.reads < first {
			if first == 1 {
				t.Fatal("the marker was not read")
			}
			return // every read has failed once
		}
		if h10, err = c.apply(10, parent, 40, 20, 200); err != nil {
			t.Fatal(err)
		}
		if _, err = c.apply(11, h10, 80, 5, 201); err != nil {
			t.Fatal(err)
		}
		c.view(func(tx kv.Tx) {
			if err := c.build(tx); err != nil {
				t.Fatal(err)
			}
			if !c.indexExact(tx) {
				t.Errorf("read %d failed: the index differs from an independent one", first)
			}
		})
	}
}

// TestBuilderDropsRecordsOfAnotherBranch: a record of a block the builder's
// tree does not stand at is not peeled. The index equals an independent one, and
// the block built on it is written.
func TestBuilderDropsRecordsOfAnotherBranch(t *testing.T) {
	c := newBuilderChain(t, 8, 8)
	base, err := c.apply(9, c.hashAt(8), 0, 200, 99) // every key is live
	if err != nil {
		t.Fatal(err)
	}
	apply := func(h uint64, parent types.Hash, first, keys int, nonce uint64) types.Hash {
		t.Helper()
		hash, err := c.apply(h, parent, first, keys, nonce)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	unwind := func(h uint64, parent types.Hash) {
		t.Helper()
		if err := c.bc.unwindForReimport(h, parent, true); err != nil {
			t.Fatal(err)
		}
	}
	branch := func() types.Hash { return apply(11, apply(10, base, 0, 20, 100), 20, 10, 101) }
	parent := branch()
	old, err := c.db.BeginRo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer old.Rollback()
	if err := c.build(old); err != nil {
		t.Fatal(err)
	}
	unwind(10, base)
	if err := c.build(old); err != nil {
		t.Fatal(err)
	}
	other := apply(10, base, 40, 5, 200)
	apply(11, other, 40, 30, 201)
	unwind(11, other)

	builder, err := c.bc.NewMinerRootComputer(old, rawdb.ReadHeader(old, parent, 11).Root)
	if err != nil {
		t.Fatal(err)
	}
	if !c.indexExact(old) {
		t.Error("the index differs from an independent one")
	}
	ibs := state.New(state.NewPlainStateReader(old))
	ibs.SetRootComputer(builder)
	ibs.BeginWriteSnapshot()
	ibs.BeginWriteCodes()
	ibs.SetNonce(histAddr(40), 500)
	blk := block.NewBlock(&block.Header{Number: uint256.NewInt(12), ParentHash: parent, Difficulty: uint256.NewInt(1),
		Root: ibs.IntermediateRoot(), BaseFee: uint256.NewInt(0)}, nil)

	unwind(10, base)
	if again := branch(); again != parent {
		t.Fatalf("the branch came back as %x, not %x", again, parent)
	}
	if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteTd(tx, parent, 11, uint256.NewInt(1))
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.bc.WriteBlockWithState(blk, nil, ibs, nil); err != nil {
		t.Fatalf("the block built meanwhile: %v", err)
	}
}

// TestBuilderFollowsABranchThatCameBack: a block is reverted, a sibling comes
// and goes, and the block comes back and is reverted once more. The builder's
// index equals an independent one afterwards.
func TestBuilderFollowsABranchThatCameBack(t *testing.T) {
	c := newBuilderChain(t, 8, 8)
	base, err := c.apply(9, c.hashAt(8), 0, 200, 99) // every key is live
	if err != nil {
		t.Fatal(err)
	}
	flip := func(first int, nonce uint64) {
		t.Helper()
		if _, err := c.apply(10, base, first, 20, nonce); err != nil {
			t.Fatal(err)
		}
		if err := c.bc.unwindForReimport(10, base, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.apply(10, base, 0, 20, 100); err != nil {
		t.Fatal(err)
	}
	c.view(func(old kv.Tx) {
		if err := c.build(old); err != nil {
			t.Fatal(err)
		}
		if err := c.bc.unwindForReimport(10, base, true); err != nil {
			t.Fatal(err)
		}
		if err := c.build(old); err != nil {
			t.Fatal(err)
		}
	})
	flip(40, 200)
	flip(0, 100)
	c.view(func(tx kv.Tx) {
		if err := c.build(tx); err != nil {
			t.Fatal(err)
		}
		if !c.indexExact(tx) {
			t.Fatal("the index differs from an independent one")
		}
	})
}

// TestBuilderFollowsTheUnwindOfADeleteOnlyBlock: such a block appends nothing,
// so the append cursor cannot tell whether the builder's tree had loaded it.
// Its sibling deletes another key: number of keys, cursor and root all agree
// with an index that still misses the first key and has the second.
func TestBuilderFollowsTheUnwindOfADeleteOnlyBlock(t *testing.T) {
	c := newBuilderChain(t, 8, 8)
	parent, h := c.hashAt(8), uint64(9)
	for first := 0; first < 5000; first += 1000 { // the two keys below lie in two sealed twigs
		var err error
		if parent, err = c.apply(h, parent, first, 1000, 99); err != nil {
			t.Fatal(err)
		}
		h++
	}
	del := func(i int) map[types.Address]*account.StateAccount {
		return map[types.Address]*account.StateAccount{histAddr(i): nil}
	}
	if _, err := c.applyChanges(h, parent, del(5)); err != nil {
		t.Fatal(err)
	}
	c.view(func(tx kv.Tx) {
		if err := c.build(tx); err != nil {
			t.Fatal(err)
		}
		if !c.indexExact(tx) {
			t.Fatal("wrong index before the unwind")
		}
	})
	if err := c.bc.unwindForReimport(h, parent, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.applyChanges(h, parent, del(2505)); err != nil {
		t.Fatal(err)
	}
	c.view(func(tx kv.Tx) {
		if err := c.build(tx); err != nil {
			t.Fatal(err)
		}
		if !c.indexExact(tx) {
			t.Fatal("wrong index after the unwind")
		}
	})
}

// TestBuilderAndUnwindsConcurrently runs builds against branch switches; run it
// with -race. Every build gets the root of its snapshot's applied block or an
// error, and once the switches stop the index is exact.
func TestBuilderAndUnwindsConcurrently(t *testing.T) {
	for seed := int64(1); seed <= 4; seed++ {
		c := newBuilderChain(t, 8, 8)
		rng := rand.New(rand.NewSource(seed))
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(stop)
			hashes := map[uint64]types.Hash{8: c.hashAt(8)}
			head := uint64(8)
			for i := range 150 {
				if head > 9 && rng.Intn(3) == 0 {
					head -= uint64(1 + rng.Intn(min(int(head-8), 3)))
					if err := c.bc.unwindForReimport(head+1, hashes[head], true); err != nil {
						t.Errorf("unwind: %v", err)
						return
					}
				}
				changes := map[types.Address]*account.StateAccount{}
				for k := range 20 {
					addr := histAddr(20*rng.Intn(8) + k)
					if rng.Intn(4) == 0 || i%10 == 9 { // every tenth block only deletes
						changes[addr] = nil
						continue
					}
					a := account.NewAccount()
					a.Nonce = uint64(1000 + i)
					changes[addr] = &a
				}
				h, err := c.applyChanges(head+1, hashes[head], changes)
				if err != nil {
					t.Errorf("apply: %v", err)
					return
				}
				head++
				hashes[head] = h
			}
		}()
		builds := 0
		for running := true; running; builds++ {
			select {
			case <-stop:
				running = false
			default:
			}
			c.view(func(tx kv.Tx) {
				time.Sleep(time.Duration(builds%4) * 100 * time.Microsecond) // let switches pass the snapshot
				if err := c.build(tx); err != nil {
					t.Errorf("build: %v", err)
				}
				if !c.indexExact(tx) {
					t.Error("wrong index")
				}
			})
		}
		wg.Wait()
		t.Logf("seed %d: %d builds", seed, builds)
	}
}

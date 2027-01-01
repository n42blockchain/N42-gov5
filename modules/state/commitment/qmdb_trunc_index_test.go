// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A block that touches a key whose row is missing from the store fails with the
// reason; without the row the root would be wrong.
func TestComputeRootRefusesUnreadableEntry(t *testing.T) {
	t.Setenv("N42_QMDB_TRUNC_INDEX", "1")
	c := newDelChain(t)
	rc := NewQMDBRootComputer()
	c.view(func(tx kv.Tx) {
		if err := rc.ReloadForBuild(tx); err != nil {
			t.Fatal(err)
		}
	})
	slot, ok := rc.Tree().IndexLookup(delKey(3))
	if ok {
		t.Fatal("a lookup without a reader found the key")
	}
	c.view(func(tx kv.Tx) {
		rc.SetCold(tx)
		slot, ok = rc.Tree().IndexLookup(delKey(3))
	})
	if !ok {
		t.Fatal("key not found")
	}
	if err := c.db.Update(t.Context(), func(tx kv.RwTx) error {
		return tx.Delete(qmdb.EntryTable, binary.BigEndian.AppendUint64(nil, slot))
	}); err != nil {
		t.Fatal(err)
	}
	c.view(func(tx kv.Tx) {
		rc.SetCold(tx)
		if _, err := rc.ComputeRoot(delAccts{rlAddr(4): qmAcct(2, 1)}, nil); err != nil {
			t.Fatalf("readable entry: %v", err)
		}
		if root, err := rc.ComputeRoot(delAccts{rlAddr(3): qmAcct(2, 1)}, nil); err == nil {
			t.Fatalf("root %x without the entry", root[:6])
		}
	})
}

// prefixRig drives a live tree and two builders, one with the whole keys in its
// index and one with prefixes, over blocks of raw keys.
type prefixRig struct {
	t       *testing.T
	db      kv.RwDB
	live    *QMDBRootComputer
	builder [2]*QMDBRootComputer // whole keys, prefixes
	rebuilt [2]int               // full rebuilds after the first load
	keys    []qmdb.Hash          // the first 2*rigPairs are pairs on one prefix
	undos   []*qmdb.BlockUndo
	rewind  []*qmdb.BlockUndo // reverted blocks the builders have not seen
	shared  int               // pairs seen with both keys live
}

const rigPairs = 60

func (r *prefixRig) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *prefixRig) block(ops []qmdb.Op) {
	r.t.Helper()
	r.must(r.db.Update(r.t.Context(), func(tx kv.RwTx) error {
		r.live.SetCold(tx)
		undo := r.apply(r.live, ops)
		if _, err := r.live.FlushTo(tx); err != nil {
			return err
		}
		r.undos = append(r.undos, undo)
		return r.mark(tx, undo)
	}))
	r.live.CommitFlushed()
	r.live.EvictFlushed()
	r.live.SetCold(nil)
}

func (r *prefixRig) mark(tx kv.RwTx, undo *qmdb.BlockUndo) error {
	n := uint64(len(r.undos))
	if undo != nil {
		if err := rawdb.WriteQMDBUndo(tx, n, undo); err != nil {
			return err
		}
	}
	return rawdb.WriteQMDBApplied(tx, n, types.Hash{byte(n), byte(n >> 8)})
}

// apply runs the ops on rc's tree and fails on an entry its index cannot read.
func (r *prefixRig) apply(rc *QMDBRootComputer, ops []qmdb.Op) *qmdb.BlockUndo {
	r.t.Helper()
	_ = rc.t.TakeIndexError()
	rc.t.StartUndoRecording()
	rc.t.ApplyOps(ops)
	undo := rc.t.StopUndoRecording()
	r.must(rc.t.TakeIndexError())
	return undo
}

// unwind takes the last block off the live tree and leaves its record for the
// builders, as a branch switch does.
func (r *prefixRig) unwind() {
	r.t.Helper()
	last := len(r.undos) - 1
	undo := r.undos[last]
	r.undos = r.undos[:last]
	r.must(r.db.Update(r.t.Context(), func(tx kv.RwTx) error {
		if err := r.live.RevertBlock(tx, undo); err != nil {
			return err
		}
		return r.mark(tx, nil)
	}))
	r.live.SetCold(nil)
	r.rewind = append(r.rewind, undo)
}

func (r *prefixRig) view(fn func(kv.Tx)) {
	r.t.Helper()
	r.must(r.db.View(r.t.Context(), func(tx kv.Tx) error { fn(tx); return nil }))
}

// reload brings both builders to the store's head, lets each build and peel a
// candidate, and compares roots and indexes after each of the three steps.
func (r *prefixRig) reload(step int, candidate []qmdb.Op) {
	r.t.Helper()
	all := []*QMDBRootComputer{r.live, r.builder[0], r.builder[1]}
	r.view(func(tx kv.Tx) {
		r.live.SetCold(tx)
		defer r.live.SetCold(nil)
		for i, rc := range r.builder {
			r.t.Setenv("N42_QMDB_TRUNC_INDEX", strconv.Itoa(i)) // the form a full load makes
			first := rc.indexTrusted == 0
			rc.SetCold(tx)
			for _, undo := range r.rewind {
				if rc.RewindForUndo(tx, undo) != nil {
					break // not trusted any more: the reload rebuilds, in both forms
				}
			}
			r.must(rc.ReloadForBuild(tx))
			if rc.IndexRebuilt() && !first {
				r.rebuilt[i]++
			}
			if whole := rc.t.IndexRange(func(qmdb.Hash, uint64) bool { return false }); whole == (i == 1) {
				r.t.Fatalf("builder %d has the wrong form of index", i)
			}
		}
		r.rewind = nil
		for i := 0; i < 2*rigPairs; i += 2 {
			_, a := all[1].t.IndexLookup(r.keys[i])
			_, b := all[1].t.IndexLookup(r.keys[i+1])
			if a && b {
				r.shared++
			}
		}
		same := func(what string, all []*QMDBRootComputer) {
			r.t.Helper()
			for _, rc := range all[1:] {
				if rc.Root() != all[0].Root() || rc.t.LiveCount() != all[0].t.LiveCount() {
					r.t.Fatalf("step %d, %s: root %x with %d keys, want %x with %d", step, what,
						rc.Root(), rc.t.LiveCount(), all[0].Root(), all[0].t.LiveCount())
				}
			}
			for i, k := range r.keys {
				want, live := all[0].t.IndexLookup(k)
				for _, rc := range all[1:] {
					if got, ok := rc.t.IndexLookup(k); ok != live || got != want {
						r.t.Fatalf("step %d, %s: key %d at slot %d,%v, want %d,%v", step, what, i, got, ok, want, live)
					}
				}
			}
		}
		same("reload", all)
		var undo [2]*qmdb.BlockUndo
		for i, rc := range all[1:] {
			undo[i] = r.apply(rc, candidate)
		}
		same("candidate", all[1:])
		for i, rc := range all[1:] {
			r.must(rc.ApplyUndo(undo[i]))
		}
		same("peel", all)
	})
}

// TestPrefixIndexFollowsTheStore: rewritten, deleted and recreated keys, pairs
// of keys on one prefix with either of them dying, and, in every second run,
// reverts of up to three blocks with others in their place. After every step the
// builder with the prefix index has the root and the slots of the one with whole
// keys. It never rebuilds its index where that one does not: without reverts,
// never. Half of the live trees have a prefix index too.
func TestPrefixIndexFollowsTheStore(t *testing.T) {
	prev := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	for seed := range uint64(8) {
		prefixLive, reverts := seed&1 == 1, seed&2 == 2
		t.Run(fmt.Sprintf("seed %d prefix live %v reverts %v", seed, prefixLive, reverts), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 1))
			r := &prefixRig{t: t, db: memdb.NewTestDB(t), live: NewQMDBRootComputer(),
				builder: [2]*QMDBRootComputer{NewQMDBRootComputer(), NewQMDBRootComputer()}}
			if prefixLive {
				r.live.t.SetIndex(qmdb.NewTruncIndex(r.live.t.SlotKeyResolver(), 0))
			}
			for i := range 3000 {
				k := qmdb.Hash(AccountKeyHash(rlAddr(i)))
				r.keys = append(r.keys, k)
				if i < rigPairs { // a second key on the same prefix
					k[31] ^= 0xff
					r.keys = append(r.keys, k)
				}
			}
			ops := func(n int) []qmdb.Op {
				picked := map[int]bool{}
				for range n {
					picked[rng.IntN(len(r.keys))] = true
					picked[rng.IntN(2*rigPairs)] = true
				}
				var out []qmdb.Op
				for i, k := range r.keys {
					if !picked[i] {
						continue
					}
					op := qmdb.Op{KeyHash: k}
					if rng.IntN(3) > 0 {
						op.Value = binary.BigEndian.AppendUint64(nil, rng.Uint64())
					}
					out = append(out, op)
				}
				slices.SortFunc(out, func(a, b qmdb.Op) int { return bytes.Compare(a.KeyHash[:], b.KeyHash[:]) })
				return out
			}
			for range 8 {
				r.block(ops(700))
			}
			r.reload(0, ops(40))
			for step := 1; step <= 60; step++ {
				if reverts && rng.IntN(3) == 0 {
					for range 1 + rng.IntN(3) {
						r.unwind()
					}
				}
				for range 1 + rng.IntN(3) {
					r.block(ops(1 + rng.IntN(60)))
				}
				r.reload(step, ops(40))
			}
			t.Logf("full rebuilds: whole keys %d, prefixes %d; %d times both keys of a pair live", r.rebuilt[0], r.rebuilt[1], r.shared)
			if r.rebuilt[1] != r.rebuilt[0] || !reverts && r.rebuilt[1] != 0 {
				t.Fatalf("full rebuilds: whole keys %d, prefixes %d", r.rebuilt[0], r.rebuilt[1])
			}
			if r.shared == 0 {
				t.Fatal("no two live keys share a prefix: nothing of that is tested")
			}
		})
	}
}

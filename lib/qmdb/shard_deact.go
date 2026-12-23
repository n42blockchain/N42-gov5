// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Sharded deactivations. The sharded apply left the old slots to the calling
// goroutine, which takes two cache misses for each: with 300k replaced
// entries a block that is the longest serial step under the tree's lock.
//
// Each step writes what no other goroutine touches:
//
//   - the undo entries: the count of old slots before a chunk fixes every
//     position, so the chunks fill the record in op order;
//   - liveness bits, live counts and active flags: the old slots are dealt
//     out by twig, and a twig has one worker;
//   - the shared sets (touched twigs, dirty upper nodes) take one insert per
//     touched twig, on the caller, once the workers are done.
//
// The twigs under the batch's new slots are made on the same goroutines
// (addTwigs): 140 of them, 128 KiB each, for a block of 290k sets.
//
// Cold old values stay with the caller: their reader is the batch's
// thread-bound transaction. The result is the serial loop's, the order of
// the undo entries and of deadFlushed included.

package qmdb

import (
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
)

// ShardDeactWorkers is the number of goroutines the sharded apply
// deactivates old slots on and makes new twigs (N42_QMDB_SHARD_DEACT; 0, the
// default, keeps the serial loops). Read once at init; tests set it directly.
var ShardDeactWorkers = func() int {
	n, err := strconv.Atoi(os.Getenv("N42_QMDB_SHARD_DEACT"))
	if err != nil || n < 0 {
		return 0
	}
	return min(n, 64)
}()

// deactEpoch numbers the sharded deactivations of the process, so that a mark
// on a twig another tree object left behind never looks like this batch's.
var deactEpoch atomic.Uint64

// deactChunk is what one op chunk hands over.
type deactChunk struct {
	parts [][]uint64 // old slots by worker, in op order
	dead  []uint64   // of them, those with a row on disk
	cold  []coldOld
}

// coldOld is an old slot whose undo value has to be read from the store.
type coldOld struct{ op, pos int }

// deactivateSharded records the undo entries of the batch's old slots and
// deactivates them, as the serial loop of applyOpsSharded does. It returns
// the number of old slots without a resident undo copy.
func (t *Tree) deactivateSharded(ops []Op, pre []shardOp, chunks []shardChunk, workers int) int {
	undo := t.rec != nil
	pos := make([]int, len(chunks))
	olds, first := 0, 0
	for i := range chunks {
		pos[i] = olds
		olds += chunks[i].olds
	}
	if olds == 0 {
		return 0
	}
	if undo {
		first = len(t.rec.Entries)
		t.rec.Entries = slices.Grow(t.rec.Entries, olds)[:first+olds]
	}
	out := make([]deactChunk, len(chunks))
	var wg sync.WaitGroup
	for i := range chunks {
		wg.Add(1)
		go func(c *shardChunk, d *deactChunk, at int) {
			defer wg.Done()
			d.parts = make([][]uint64, workers)
			for p := range d.parts {
				d.parts[p] = make([]uint64, 0, c.olds/workers+c.olds/(4*workers)+8)
			}
			for i := c.lo; i < c.hi; i++ {
				p := &pre[i]
				if !p.hasOld {
					continue
				}
				if !p.undoOK {
					d.cold = append(d.cold, coldOld{op: i, pos: at})
				} else {
					t.rec.Entries[at] = UndoEntry{Slot: p.old, KeyHash: ops[i].KeyHash, Value: p.undoVal}
				}
				at++
				w := int(p.old/TwigSize) % workers
				d.parts[w] = append(d.parts[w], p.old)
				if t.rowOnDisk(p.old) {
					d.dead = append(d.dead, p.old)
				}
			}
		}(&chunks[i], &out[i], first+pos[i])
	}
	wg.Wait()

	epoch := deactEpoch.Add(1)
	touched := make([][]int, workers)
	for w := range touched {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range out {
				for _, slot := range out[i].parts[w] {
					id := int(slot / TwigSize)
					tw := t.twigs[id]
					if local := slot % TwigSize; tw.bit(local) {
						tw.setBit(local, false)
						tw.live--
						if tw.deactMark != epoch {
							tw.deactMark = epoch
							tw.metaDirty = true
							touched[w] = append(touched[w], id)
						}
					}
					if slot >= t.entriesBase {
						if j := slot - t.entriesBase; j < uint64(len(t.entries)) {
							t.entries[j].active = false
						}
					}
				}
			}
		}(w)
	}
	cold, holes := 0, false
	for i := range out {
		cold += len(out[i].cold)
		if !undo {
			continue
		}
		for _, c := range out[i].cold {
			if v, ok := t.readDeactivationCold(pre[c.op].old, ops[c.op].KeyHash); ok {
				t.rec.Entries[c.pos] = UndoEntry{Slot: pre[c.op].old, KeyHash: ops[c.op].KeyHash, Value: v}
			} else {
				t.rec.Entries[c.pos].Value = nil
				holes = true
			}
		}
	}
	wg.Wait()

	if holes { // the record is poisoned; keep its entries the serial loop's
		missing := map[int]bool{}
		for i := range out {
			for _, c := range out[i].cold {
				if t.rec.Entries[c.pos].Value == nil {
					missing[c.pos] = true
				}
			}
		}
		kept := t.rec.Entries[:first]
		for i := first; i < first+olds; i++ {
			if !missing[i] {
				kept = append(kept, t.rec.Entries[i])
			}
		}
		t.rec.Entries = kept
	}
	for _, ids := range touched {
		for _, id := range ids {
			t.noteTwig(t.twigs[id], id)
			if t.bitsTouched == nil {
				t.bitsTouched = make(map[int]struct{}, 16)
			}
			t.bitsTouched[id] = struct{}{}
			t.markUpperDirty(id)
		}
	}
	for i := range out {
		t.deadFlushed = append(t.deadFlushed, out[i].dead...)
	}
	t.rootDirty = true
	return cold
}

// addTwigs appends new twigs up to twig id, made by several goroutines.
func (t *Tree) addTwigs(id, workers int) {
	from := len(t.twigs)
	n := id + 1 - from
	if n < 2 {
		return // twigFor makes it
	}
	t.twigs = slices.Grow(t.twigs, n)[:from+n]
	fresh := t.twigs[from:]
	workers = min(workers, n)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(part []*twig) {
			defer wg.Done()
			for i := range part {
				part[i] = newTwig()
			}
		}(fresh[w*n/workers : (w+1)*n/workers])
	}
	wg.Wait()
	for i, tw := range fresh {
		t.noteTwig(tw, from+i)
	}
}

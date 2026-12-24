// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Row capture on several goroutines. The lag writer's hand-off flushes the
// tree into a row buffer while it holds the tree's lock, and the next block
// waits for that lock. Building the rows only reads the tree, so with the
// switch on workers build them in chunks, and the chunks are joined in slot
// (or reclaim) order: the buffer holds the same rows in the same order as the
// serial loop leaves there. Keys and values share allocations.
//
// Everything that changes the tree (the staged lists, the twigs' flags) stays
// on the flushing goroutine. Whatever the chunks do not cover -- a cold or
// hash-only slot, a small flush, a sink that is not a buffer -- takes the
// serial loop, before anything was written.

package qmdb

import (
	"encoding/binary"
	"math/bits"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
)

// CaptureWorkers is the number of goroutines that build the rows of a flush
// into a BulkSink (N42_QMDB_CAPTURE_WORKERS; 0, the default, and 1 keep the
// serial loop). Read once at init; tests set it directly.
var CaptureWorkers = func() int {
	n, err := strconv.Atoi(os.Getenv("N42_QMDB_CAPTURE_WORKERS"))
	if err != nil || n < 0 {
		return 0
	}
	return min(n, 64)
}()

// FlushRow is one captured row: a put, or with Del a delete.
type FlushRow struct {
	Table      string
	Key, Value []byte
	Del        bool
}

// BulkSink is a sink that only keeps rows for a later replay and can take
// many at once: GrowRows adds n rows at the end and returns them to be filled
// in by the caller, in any order, before its next call. About spare more rows
// will follow: a buffer that has to move makes room for them too.
type BulkSink interface {
	PutDeleter
	GrowRows(n, spare int) ([]FlushRow, error)
}

const (
	captureMinRows = 1024      // fewer are built serially
	captureBlock   = 256 << 10 // the largest allocation of keys and values
	captureChunks  = 4         // chunks per worker at most, for uneven cores
	captureSpare   = 4096      // room for the twig, leaf and meta rows at most
)

// captureChunk is the fewest slots worth a chunk of their own; tests lower it.
var captureChunk = 2048

// flushCapture is one FlushTo's way to its BulkSink.
type flushCapture struct {
	t       *Tree
	sink    BulkSink
	pack    *EntryPacker // set: entries leave as packs, at Finish
	workers int
}

// captureTo returns nil when p has to be fed row by row.
func (t *Tree) captureTo(p Putter) *flushCapture {
	if CaptureWorkers <= 1 {
		return nil
	}
	c := &flushCapture{t: t, workers: CaptureWorkers}
	if pk, ok := p.(*EntryPacker); ok {
		if !entryPackOn || pk.rows == nil || len(pk.order) != 0 || len(pk.ready) != 0 {
			return nil
		}
		c.pack, p = pk, pk.rows
	}
	s, ok := p.(BulkSink)
	if !ok {
		return nil
	}
	c.sink = s
	return c
}

// each runs f(0) .. f(n-1) on the workers.
func (c *flushCapture) each(n int, f func(i int)) {
	var next atomic.Int64
	run := func() {
		for {
			i := int(next.Add(1)) - 1
			if i >= n {
				return
			}
			f(i)
		}
	}
	var wg sync.WaitGroup
	for w := 1; w < min(c.workers, n); w++ {
		wg.Add(1)
		go func() { defer wg.Done(); run() }()
	}
	run()
	wg.Wait()
}

// chunks is the number of chunks for n slots: a small flush is not worth the
// goroutines, nor the memory every chunk opens.
func (c *flushCapture) chunks(n int) int {
	return max(1, min(c.workers*captureChunks, n/captureChunk))
}

// spareRows is the room GrowRows is asked to leave behind n rows.
func spareRows(n int) int { return min(captureSpare, 256+n/4) }

// add hands the chunks' rows to the sink, in chunk order.
func (c *flushCapture) add(chunks [][]FlushRow) error {
	at, n := make([]int, len(chunks)), 0
	for i := range chunks {
		at[i] = n
		n += len(chunks[i])
	}
	if n == 0 {
		return nil
	}
	rows, err := c.sink.GrowRows(n, spareRows(n))
	if err != nil {
		return err
	}
	c.each(len(chunks), func(i int) { copy(rows[at[i]:], chunks[i]) })
	return nil
}

// rowBytes cuts keys and values from shared blocks. A full block is left to
// the rows that point into it. The next one is made for what is left to do:
// slots more slots of about perSlot bytes.
type rowBytes struct {
	b              []byte
	slots, perSlot int
}

func (r *rowBytes) take(n int) []byte {
	if cap(r.b)-len(r.b) < n {
		r.b = make([]byte, 0, max(n, min(captureBlock, r.slots*r.perSlot)))
	}
	at := len(r.b)
	r.b = r.b[:at+n]
	return r.b[at : at+n : at+n]
}

func (r *rowBytes) key(v uint64) []byte {
	k := r.take(8)
	binary.BigEndian.PutUint64(k, v)
	return k
}

// entries builds the entry rows of the slots [from, t.nextSlot). ok is false,
// and nothing is written, when the serial loop has to do it.
func (c *flushCapture) entries(from uint64) (rows, size int, ok bool, err error) {
	t := c.t
	to := min(t.nextSlot, t.entriesBase+uint64(len(t.entries)))
	if from < t.entriesBase || to < from+captureMinRows {
		return 0, 0, false, nil
	}
	skipDead := t.leafStore != nil && !t.retainDeadRows()
	// A pack belongs to one chunk.
	first, last := from/EntryPackSlots, (to-1)/EntryPackSlots+1
	n := min(uint64(c.chunks(int(to-from))), last-first)
	type result struct {
		rows    []FlushRow
		n, size int
	}
	out := make([]result, n)
	var refused atomic.Bool
	c.each(int(n), func(i int) {
		lo := max(from, (first+uint64(i)*(last-first)/n)*EntryPackSlots)
		hi := min(to, (first+uint64(i+1)*(last-first)/n)*EntryPackSlots)
		var mem rowBytes
		var r result
		if c.pack != nil {
			r.rows = make([]FlushRow, 0, (hi-lo)/EntryPackSlots+2*EntryPackSlots)
		} else {
			r.rows = make([]FlushRow, 0, hi-lo)
		}
		for s := lo; s < hi; {
			end := min(hi, (s/EntryPackSlots+1)*EntryPackSlots)
			group := t.entries[s-t.entriesBase : end-t.entriesBase]
			var mask uint32
			packed := 4
			for j := range group {
				e := &group[j]
				if !e.active && skipDead {
					continue
				}
				if e.hashOnly {
					refused.Store(true)
					return
				}
				mask |= 1 << ((s + uint64(j)) % EntryPackSlots)
				l := 32 + len(e.value)
				r.n, r.size = r.n+1, r.size+8+l
				packed += uvarintLen(uint64(l)) + l
			}
			// A new block is sized by this group; rows of one entry have a key each.
			mem.slots, mem.perSlot = int(hi-s), (packed+8*bits.OnesCount32(mask))/len(group)+1
			if c.pack != nil && mask == 1<<EntryPackSlots-1 {
				mem.perSlot = (packed+8)/EntryPackSlots + 1
				row := mem.take(packed)
				binary.LittleEndian.PutUint32(row, mask)
				w := 4
				for j := range group {
					e := &group[j]
					w += binary.PutUvarint(row[w:], uint64(32+len(e.value)))
					w += copy(row[w:], e.keyHash[:])
					w += copy(row[w:], e.value)
				}
				r.rows = append(r.rows, FlushRow{Table: EntryPackTable, Key: mem.key(s / EntryPackSlots), Value: row})
			} else {
				for j := range group {
					if mask&(1<<((s+uint64(j))%EntryPackSlots)) == 0 {
						continue
					}
					e := &group[j]
					row := mem.take(32 + len(e.value))
					copy(row[copy(row, e.keyHash[:]):], e.value)
					r.rows = append(r.rows, FlushRow{Table: EntryTable, Key: mem.key(s + uint64(j)), Value: row})
				}
			}
			s = end
		}
		residentHits[i&63].n.Add(hi - lo)
		out[i] = r
	})
	if refused.Load() {
		return 0, 0, false, nil
	}
	chunks := make([][]FlushRow, n)
	for i := range out {
		chunks[i], rows, size = out[i].rows, rows+out[i].n, size+out[i].size
	}
	if c.pack != nil {
		c.pack.ready = chunks
		return rows, size, true, nil
	}
	return rows, size, true, c.add(chunks)
}

// dead builds the deletes of deadFlushed and stages their slots. ok is false,
// and nothing is written or staged, when the serial loop has to do it.
func (c *flushCapture) dead() (ok bool, err error) {
	t := c.t
	if len(t.deadFlushed) < captureMinRows {
		return false, nil
	}
	n := c.chunks(len(t.deadFlushed))
	part := func(i int) []uint64 {
		return t.deadFlushed[i*len(t.deadFlushed)/n : (i+1)*len(t.deadFlushed)/n]
	}
	// Normally every blob is known to be on disk, and the walk that looks for
	// the missing ones (ensureBlobsForReclaim) has nothing to find.
	var missing atomic.Bool
	c.each(n, func(i int) {
		for _, s := range part(i) {
			if id := int(s / TwigSize); id < len(t.twigs) && t.twigs[id].needsBlobCheck() {
				missing.Store(true)
				return
			}
		}
	})
	if missing.Load() {
		return false, nil
	}
	slots := make([][]uint64, n)
	c.each(n, func(i int) {
		slots[i] = part(i)
		if !entryPackOn {
			return
		}
		var drop []uint64
		for _, s := range slots[i] {
			if t.packDead(s) {
				drop = append(drop, s)
			}
		}
		slots[i] = drop
	})
	gone := slots // the slots that get a row
	if entryPackOn && packDelOnce {
		var first []uint64
		for i := range slots {
			for _, s := range slots[i] {
				if t.packsGone.add(s) {
					first = append(first, s)
				}
			}
		}
		gone = [][]uint64{first}
	}
	at, total := make([]int, len(gone)), 0
	for i := range gone {
		at[i] = total
		total += len(gone[i])
	}
	if total == 0 { // no slot to stage either
		return true, nil
	}
	spare := spareRows(total)
	if c.pack != nil {
		for _, r := range c.pack.ready {
			spare += len(r)
		}
	}
	rows, err := c.sink.GrowRows(total, spare)
	if err != nil {
		return true, err
	}
	c.each(len(gone), func(i int) {
		keys := make([]byte, 8*len(gone[i]))
		for j, s := range gone[i] {
			k := keys[8*j : 8*j+8 : 8*j+8]
			if entryPackOn {
				binary.BigEndian.PutUint64(k, s/EntryPackSlots)
				rows[at[i]+j] = FlushRow{Table: EntryPackTable, Key: k, Del: true}
			} else {
				binary.BigEndian.PutUint64(k, s)
				rows[at[i]+j] = FlushRow{Table: EntryTable, Key: k, Del: true}
			}
		}
	})
	for _, s := range slots {
		t.stagedDead = append(t.stagedDead, s...)
	}
	return true, nil
}

// leafBlobs encodes the leaf blobs of the twigs sel, nil for an evicted one.
func (c *flushCapture) leafBlobs(sel []int) [][]byte {
	out := make([][]byte, len(sel))
	c.each(len(sel), func(i int) {
		if nodes := c.t.twigs[sel[i]].nodes; nodes != nil {
			out[i] = encodeSparseLeaves(nodes)
		}
	})
	return out
}

func uvarintLen(v uint64) int {
	n := 1
	for ; v >= 0x80; v >>= 7 {
		n++
	}
	return n
}

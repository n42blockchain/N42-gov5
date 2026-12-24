// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"testing"
)

// bulkRows is a row buffer that fails after failAt rows, if set.
type bulkRows struct {
	rows   []FlushRow
	failAt int
	grown  int
}

var errBulkFull = errors.New("injected sink failure")

func (b *bulkRows) add(n int) error {
	if b.failAt > 0 && len(b.rows)+n > b.failAt {
		return errBulkFull
	}
	return nil
}

func (b *bulkRows) Put(table string, k, v []byte) error {
	if err := b.add(1); err != nil {
		return err
	}
	b.rows = append(b.rows, FlushRow{Table: table, Key: k, Value: v})
	return nil
}

func (b *bulkRows) Delete(table string, k []byte) error {
	if err := b.add(1); err != nil {
		return err
	}
	b.rows = append(b.rows, FlushRow{Table: table, Key: k, Del: true})
	return nil
}

func (b *bulkRows) GrowRows(n, spare int) ([]FlushRow, error) {
	if err := b.add(n); err != nil {
		return nil, err
	}
	b.grown++
	at := len(b.rows)
	if cap(b.rows)-at < n {
		b.rows = slices.Grow(b.rows, n+spare)
	}
	b.rows = b.rows[:at+n]
	return b.rows[at:], nil
}

func setCaptureWorkers(n int) func() {
	prev := CaptureWorkers
	CaptureWorkers = n
	return func() { CaptureWorkers = prev }
}

// captureSide is one tree over its own store, flushed with its own setting.
type captureSide struct {
	workers int
	once    bool // N42_QMDB_PACK_DEL_ONCE
	tr      *Tree
	store   mapStore
	lag     EvictLag
	through uint64
	grown   int
}

func (s *captureSide) wire() {
	s.tr.SetCold(ColdReaderFromGetter(s.store))
	s.tr.SetLeafStore(LeafStoreFromGetter(s.store))
}

func (s *captureSide) flush(failAt int) (*bulkRows, uint64, int, error) {
	defer setCaptureWorkers(s.workers)()
	defer SetPackDelOnceForTest(s.once)()
	if s.workers == 16 { // many small chunks
		defer func(prev int) { captureChunk = prev }(captureChunk)
		captureChunk = 64
	}
	buf := &bulkRows{failAt: failAt}
	sink, finish := FlushSink(buf, false)
	next, n, err := s.tr.FlushTo(sink, s.through)
	if err == nil {
		err = finish()
	}
	s.grown += buf.grown
	return buf, next, n, err
}

func (s *captureSide) commit(t *testing.T, buf *bulkRows, next uint64) {
	t.Helper()
	to, finish := ReplaySink(s.store)
	for _, r := range buf.rows {
		var err error
		if r.Del {
			err = to.Delete(r.Table, r.Key)
		} else {
			err = to.Put(r.Table, r.Key, r.Value)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	s.tr.CommitFlush()
	s.through = next
	s.lag.Evict(s.tr, next, next)
}

// expect is what the side's buffer must hold when the serial flush without
// switches left rows.
func (s *captureSide) expect(rows []FlushRow) []FlushRow {
	if !s.once {
		return rows
	}
	var out []FlushRow
	seen := map[string]bool{}
	for _, r := range rows {
		if r.Del && r.Table == EntryPackTable {
			if seen[string(r.Key)] {
				continue
			}
			seen[string(r.Key)] = true
		}
		out = append(out, r)
	}
	return out
}

func sameRows(a, b []FlushRow) error {
	if len(a) != len(b) {
		return fmt.Errorf("%d rows and %d", len(a), len(b))
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Table != y.Table || x.Del != y.Del || !bytes.Equal(x.Key, y.Key) || !bytes.Equal(x.Value, y.Value) {
			return fmt.Errorf("row %d: %s %x del=%v and %s %x del=%v", i, x.Table, x.Key, x.Del, y.Table, y.Key, y.Del)
		}
	}
	return nil
}

// TestCaptureWorkersSameRows: the row buffer holds the serial loop's rows, in
// its order, and the tree the same staged state, over random blocks with
// deletes, re-created and repeated keys, undos, failed flushes with a retry,
// and reloads.
func TestCaptureWorkersSameRows(t *testing.T) {
	for _, pack := range []bool{false, true} {
		for _, lag := range []int{0, 2} {
			for _, keepDead := range []bool{false, true} {
				t.Run(fmt.Sprintf("pack=%v/lag=%d/keepDead=%v", pack, lag, keepDead), func(t *testing.T) {
					defer SetEntryPackForTest(pack)()
					testCaptureWorkers(t, lag, keepDead)
				})
			}
		}
	}
}

func first0(first, buf *bulkRows) *bulkRows {
	if first == nil {
		return buf
	}
	return first
}

func testCaptureWorkers(t *testing.T, lag int, keepDead bool) {
	sides := []*captureSide{{workers: 0}, {workers: 2}, {workers: 16}, {workers: 0, once: true}, {workers: 16, once: true}}
	for _, s := range sides {
		s.tr, s.store, s.lag = New(), newMapStore(), EvictLag{K: lag}
		s.wire()
		s.tr.SetRetainDeadEntryRows(keepDead)
	}
	same := func(round int, what string, get func(s *captureSide) any) {
		t.Helper()
		want := fmt.Sprint(get(sides[0]))
		for _, s := range sides[1:] {
			if got := fmt.Sprint(get(s)); got != want {
				t.Fatalf("round %d, %d workers, once=%v: %s differs from the serial flush", round, s.workers, s.once, what)
			}
		}
	}
	sameStore := func(round int) {
		t.Helper()
		for _, s := range sides[1:] {
			if !reflect.DeepEqual(s.store, sides[0].store) {
				t.Fatalf("round %d, %d workers: the store differs from the serial one", round, s.workers)
			}
		}
	}
	rng := rand.New(rand.NewSource(11))
	failures, deletes, repeats := 0, 0, 0
	rounds := 25
	if testing.Short() {
		rounds = 15
	}
	for round := 0; round < rounds; round++ {
		n, seed := []int{0, 3, 900, 1100, 6000, 9000}[rng.Intn(6)], rng.Int63()
		undo := make([]*BlockUndo, len(sides))
		for i, s := range sides {
			r := rand.New(rand.NewSource(seed))
			s.tr.StartUndoRecording()
			for j := 0; j < n; j++ {
				k := uint64(r.Intn(8000)) // repeated keys die before the flush
				if r.Intn(8) == 0 {
					s.tr.Delete(key(k))
				} else {
					s.tr.Set(key(k), bytes.Repeat([]byte{byte(j)}, r.Intn(140)))
				}
			}
			undo[i] = s.tr.StopUndoRecording()
		}
		staged := func(s *captureSide) any { return s.tr.stagedDead }
		queued := func(s *captureSide) any { return s.tr.deadFlushed }
		// A flush that fails somewhere, its abort, and the retry below. The
		// buffers of a failed flush are thrown away, so only the tree counts.
		// A bulk call fails before it stages, the row loop after some rows,
		// but the abort leaves the same slots queued.
		if n > 0 && rng.Intn(3) == 0 {
			at := 1 + rng.Intn(n)
			if rng.Intn(2) == 0 {
				at = 1 + rng.Intn(20) // packs are few
			}
			for _, s := range sides {
				if _, _, _, err := s.flush(at); err == nil {
					continue
				}
				failures++
				s.tr.AbortFlush()
			}
			same(round, "the reclaim queue after an abort, as a set", func(s *captureSide) any {
				q := slices.Clone(s.tr.deadFlushed)
				slices.Sort(q)
				return slices.Compact(q)
			})
			// The twigs written before the failure are written again, and the
			// queues get one order, so that the retries can be compared.
			for _, s := range sides {
				s.tr.ForceDirty()
				for _, tw := range s.tr.twigs {
					tw.metaDirty = true
				}
				q := s.tr.deadFlushed
				slices.Sort(q)
				s.tr.deadFlushed = slices.Compact(q)
			}
		}
		var first *bulkRows
		var next uint64
		bufs := make([]*bulkRows, len(sides))
		for i, s := range sides {
			buf, nx, size, err := s.flush(0)
			if err != nil {
				t.Fatal(err)
			}
			bufs[i], repeats = buf, repeats+len(first0(first, buf).rows)-len(buf.rows)
			if i == 0 {
				first, next = buf, nx
			} else if err := sameRows(s.expect(first.rows), buf.rows); err != nil || nx != next {
				t.Fatalf("round %d, %d workers: %v; cursor %d, want %d", round, s.workers, err, nx, next)
			}
			st := s.tr.LastFlushStats()
			if w := sides[0].tr.LastFlushStats(); st.EntryRows != w.EntryRows || st.DeadRows != w.DeadRows || st.LeafRowsN != w.LeafRowsN || size == 0 {
				t.Fatalf("round %d, %d workers: counts %+v, serial %+v", round, s.workers, st, w)
			}
			deletes += st.DeadRows
		}
		same(round, "the staged list", staged)
		same(round, "the reclaim queue", queued)
		if rng.Intn(4) == 0 { // the write failed after the capture
			for _, s := range sides {
				s.tr.AbortFlush()
				for _, tw := range s.tr.twigs {
					tw.metaDirty = true
				}
			}
			same(round, "the reclaim queue after a failed write", queued)
			first = nil
			for i, s := range sides {
				buf, nx, _, err := s.flush(0)
				if err != nil {
					t.Fatal(err)
				}
				bufs[i] = buf
				if i == 0 {
					first, next = buf, nx
				} else if err := sameRows(s.expect(first.rows), buf.rows); err != nil {
					t.Fatalf("round %d, %d workers, retry: %v", round, s.workers, err)
				}
			}
			_ = next
		}
		for i, s := range sides {
			s.commit(t, bufs[i], next)
		}
		sameStore(round)
		same(round, "the window", func(s *captureSide) any { return []uint64{s.tr.entriesBase, uint64(len(s.tr.entries))} })
		if rng.Intn(6) == 0 {
			for i, s := range sides {
				var pd PutDeleter = s.store
				if entryPackOn {
					pd = NewEntryPacker(s.store, true)
				}
				restore := SetPackDelOnceForTest(s.once)
				ft, err := s.tr.ApplyUndoWithStorage(pd, undo[i], s.through)
				restore()
				if err != nil {
					t.Fatal(err)
				}
				s.through = ft
				s.tr.CommitFlush()
				s.lag.Reset()
			}
			sameStore(round)
		}
		if rng.Intn(6) == 0 {
			for _, s := range sides {
				s.tr, s.lag = New(), EvictLag{K: lag}
				s.wire()
				if err := s.tr.LoadFrom(s.store); err != nil {
					t.Fatal(err)
				}
				s.tr.SetRetainDeadEntryRows(keepDead)
			}
		}
		same(round, "the root", func(s *captureSide) any { return s.tr.Root() })
	}
	sameStore(rounds)
	for _, s := range sides[1:] {
		if s.workers > 0 && s.grown == 0 {
			t.Fatalf("%d workers: no row was captured in bulk", s.workers)
		}
	}
	if entryPackOn && !keepDead != (repeats > 0) {
		t.Fatalf("%d repeated pack deletes left out", repeats)
	}
	if sides[0].grown != 0 || failures == 0 || deletes == 0 && !keepDead {
		t.Fatalf("serial side captured in bulk %d times, %d failures, %d deletes", sides[0].grown, failures, deletes)
	}
}

// TestCaptureTwoFlushesOnePacker: a packer that took a second flush before
// Finish says so instead of losing entries.
func TestCaptureTwoFlushesOnePacker(t *testing.T) {
	defer SetEntryPackForTest(true)()
	defer setCaptureWorkers(4)()
	tr := New()
	set := func(lo, hi uint64) {
		for i := lo; i < hi; i++ {
			tr.Set(key(i), val(i))
		}
	}
	sink, finish := FlushSink(&bulkRows{}, false)
	set(0, 3000)
	next, _, err := tr.FlushTo(sink, 0)
	if err != nil {
		t.Fatal(err)
	}
	set(3000, 3010)
	if _, _, err := tr.FlushTo(sink, next); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err == nil {
		t.Fatal("Finish took two flushes")
	}
}

// TestCaptureMemory: a capture opens no more chunks than its rows are worth,
// and its blocks hold little more than the rows.
func TestCaptureMemory(t *testing.T) {
	c := &flushCapture{workers: 8}
	for n, want := range map[int]int{0: 1, 1100: 1, 4096: 2, 60_000: 29, 313_000: 32} {
		if got := c.chunks(n); got != want {
			t.Errorf("%d slots: %d chunks, want %d", n, got, want)
		}
	}
	for _, slots := range []int{10, 1000, 100_000} {
		m, sum := rowBytes{}, 0
		var last *byte
		for left := slots; left > 0; left-- {
			m.slots, m.perSlot = left, 50
			m.take(50)
			if p := &m.b[:1][0]; p != last {
				last, sum = p, sum+cap(m.b)
			}
		}
		if rows := 50 * slots; sum < rows || sum > rows+rows/50 {
			t.Errorf("%d bytes of blocks for %d bytes of rows", sum, rows)
		}
	}
}

// TestCaptureWorkersFallBack: the cases that belong to the serial loop.
func TestCaptureWorkersFallBack(t *testing.T) {
	defer setCaptureWorkers(8)()
	build := func(workers int, prep func(tr *Tree, s mapStore)) (*bulkRows, error) {
		tr, s := New(), newMapStore()
		for i := uint64(0); i < 5000; i++ {
			tr.Set(key(i), val(i))
		}
		tr.Root()
		prep(tr, s)
		side := &captureSide{workers: workers, tr: tr, store: s}
		buf, _, _, err := side.flush(0)
		return buf, err
	}
	hashOnly := func(tr *Tree, _ mapStore) { tr.entries[4000].hashOnly = true }
	var want *HashOnlySlotError
	for _, w := range []int{0, 8} {
		buf, err := build(w, hashOnly)
		if !errors.As(err, &want) || want.Slot != 4000 {
			t.Fatalf("%d workers: %v", w, err)
		}
		if entryPackOn != (len(buf.rows) == 0) {
			t.Fatalf("%d workers: %d rows before the error", w, len(buf.rows))
		}
	}
	// Rows without blobs: the twigs are rebuilt first, and written.
	noBlobs := func(workers int) []FlushRow {
		tr, s := New(), newMapStore()
		for i := uint64(0); i < 5000; i++ {
			tr.Set(key(i), val(i))
		}
		next, _, err := tr.FlushTo(s, 0)
		if err != nil {
			t.Fatal(err)
		}
		tr.CommitFlush()
		tr.SetCold(ColdReaderFromGetter(s))
		tr.EvictThrough(next)
		tr.EvictTwigsThrough(next)
		tr.SetLeafStore(LeafStoreFromGetter(s))
		for i := uint64(0); i < 3000; i++ {
			tr.Set(key(i), val(i+1))
		}
		side := &captureSide{workers: workers, tr: tr, store: s, through: next}
		buf, _, _, err := side.flush(0)
		if err != nil {
			t.Fatal(err)
		}
		if tr.LastFlushStats().LeafRowsN < 3 {
			t.Fatalf("%d leaf blobs", tr.LastFlushStats().LeafRowsN)
		}
		return buf.rows
	}
	defer SetEntryPackForTest(false)()
	if err := sameRows(noBlobs(0), noBlobs(8)); err != nil {
		t.Fatal(err)
	}
}

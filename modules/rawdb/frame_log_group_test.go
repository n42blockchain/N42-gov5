// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n42blockchain/N42/lib/kv"
)

func openGroupLogForTest(t *testing.T, segment int64) (*frameLog, kv.RwDB, string) {
	t.Helper()
	prev := frameLogSegmentBytes
	frameLogSegmentBytes = segment
	restore := SetFrameLogGroupForTest(true)
	copyFn, syncFn := frameLogGroupCopy, frameLogGroupSync
	t.Cleanup(func() {
		frameLogSegmentBytes = prev
		frameLogGroupCopy, frameLogGroupSync = copyFn, syncFn
		restore()
	})
	db, dir := newFrameLogTestStore(t), t.TempDir()
	l, err := openFrameLog(dir, db, 0)
	if err != nil {
		t.Fatal(err)
	}
	return l, db, dir
}

func mustHoldWrites(t *testing.T, l *frameLog, writes ...int) {
	t.Helper()
	for _, w := range writes {
		hs, raws := leanTestWrite(w, 4)
		got, err := l.read(hs)
		if err != nil {
			t.Fatal(err)
		}
		for i := range hs {
			if !bytes.Equal(got[i], raws[i]) {
				t.Fatalf("write %d frame %d: %d bytes, want %d", w, i, len(got[i]), len(raws[i]))
			}
		}
	}
}

func goWrite(l *frameLog, w int) chan error {
	c := make(chan error, 1)
	go func() {
		hs, raws := leanTestWrite(w, 4)
		c <- l.write(context.Background(), hs, raws, nil)
	}()
	return c
}

func waitPlaces(t *testing.T, l *frameLog, n int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		l.mu.Lock()
		got := len(l.line.places)
		l.mu.Unlock()
		if got == n {
			return
		}
	}
	t.Fatalf("never %d writes in line", n)
}

// One write after the other leaves the same files and index as the copying
// path, across segment rolls.
func TestFrameLogGroupByteIdentical(t *testing.T) {
	prev := frameLogSegmentBytes
	frameLogSegmentBytes = 3000
	defer func() { frameLogSegmentBytes = prev }()
	seq := [][2]int{{0, 3}, {1, 5}, {2, 1}, {3, 7}, {4, 4}, {5, 9}, {6, 2}, {7, 6}}
	want := runFrameLogWrites(t, false, seq)
	defer SetFrameLogGroupForTest(true)()
	want.equal(t, runFrameLogWrites(t, false, seq))
}

// Many writers at once, with rolls: every reported frame is there, in this
// process and after a restart. Run with -race.
func TestFrameLogGroupConcurrentWriters(t *testing.T) {
	l, db, dir := openGroupLogForTest(t, 4000)
	const writers = 24
	var wg sync.WaitGroup
	all := make([]int, writers)
	for w := range all {
		all[w] = w
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := <-goWrite(l, w); err != nil {
				t.Error(err)
			}
			mustHoldWrites(t, l, w)
		}()
	}
	wg.Wait()
	l.close()
	l2, err := openFrameLog(dir, db, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.close()
	mustHoldWrites(t, l2, all...)
}

// A write whose own bytes are in the file is not reported while the one in
// front of it is still being copied; a node that dies then finds what was
// reported and stands before the gap.
func TestFrameLogGroupGapIsNeverReported(t *testing.T) {
	for _, segment := range []int64{1 << 20, 700} { // all in one segment; one write per segment
		l, db, dir := openGroupLogForTest(t, segment)
		if err := <-goWrite(l, 0); err != nil {
			t.Fatal(err)
		}
		hold, copyFn := make(chan struct{}), frameLogGroupCopy
		var held atomic.Bool
		frameLogGroupCopy = func(f *os.File, iov [][]byte, off int64) error {
			if held.CompareAndSwap(false, true) {
				<-hold
			}
			return copyFn(f, iov, off)
		}
		first := goWrite(l, 1)
		waitPlaces(t, l, 1)
		second := goWrite(l, 2)
		waitPlaces(t, l, 2)
		select {
		case <-second:
			t.Fatal("a write behind a gap was reported")
		case <-time.After(100 * time.Millisecond):
		}

		// The process dies here: a second log opens the same files.
		crashed, err := openFrameLog(dir, db, 0)
		if err != nil {
			t.Fatal(err)
		}
		mustHoldWrites(t, crashed, 0)
		hs, _ := leanTestWrite(1, 4)
		if got, err := crashed.read(hs); err != nil || got[0] != nil {
			t.Fatalf("the gap reads as a frame: %v, err %v", got[0], err)
		}
		if err := <-goWrite(crashed, 3); err != nil {
			t.Fatal(err)
		}
		mustHoldWrites(t, crashed, 0, 3)
		crashed.close()
		close(hold)
		<-first
		<-second
		l.close()
	}
}

// Writes that wait together share a sync.
func TestFrameLogGroupSharesASync(t *testing.T) {
	l, _, _ := openGroupLogForTest(t, 1<<20)
	defer l.close()
	hold, syncFn := make(chan struct{}), frameLogGroupSync
	var syncs atomic.Int32
	frameLogGroupSync = func(f *os.File) error {
		if syncs.Add(1) == 1 {
			<-hold
		}
		return syncFn(f)
	}
	done := []chan error{goWrite(l, 0)}
	waitPlaces(t, l, 1)
	for w := 1; w < 5; w++ {
		done = append(done, goWrite(l, w))
	}
	waitPlaces(t, l, 5)
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		l.mu.Lock()
		n := 0
		for _, p := range l.line.places {
			if p.copied {
				n++
			}
		}
		l.mu.Unlock()
		if n == 5 {
			break
		}
	}
	close(hold)
	for _, c := range done {
		if err := <-c; err != nil {
			t.Fatal(err)
		}
	}
	if n := syncs.Load(); n != 2 {
		t.Errorf("%d syncs for one write and four behind it, want 2", n)
	}
	mustHoldWrites(t, l, 0, 1, 2, 3, 4)
}

// A failed copy or sync fails the writes at and behind it, none before it,
// and the log goes on from the last durable place.
func TestFrameLogGroupFailure(t *testing.T) {
	for _, segment := range []int64{1 << 20, 700} {
		for _, inSync := range []bool{false, true} {
			l, db, dir := openGroupLogForTest(t, segment)
			if err := <-goWrite(l, 0); err != nil {
				t.Fatal(err)
			}
			broken := errors.New("broken disk")
			hold := make(chan struct{})
			var fail atomic.Bool
			fail.Store(true)
			copyFn, syncFn := frameLogGroupCopy, frameLogGroupSync
			var copies atomic.Int32
			frameLogGroupCopy = func(f *os.File, iov [][]byte, off int64) error {
				if copies.Add(1) == 1 {
					<-hold
					if !inSync {
						return broken
					}
				}
				return copyFn(f, iov, off)
			}
			frameLogGroupSync = func(f *os.File) error {
				if inSync && fail.Load() {
					return broken
				}
				return syncFn(f)
			}
			first := goWrite(l, 1)
			waitPlaces(t, l, 1)
			second := goWrite(l, 2)
			waitPlaces(t, l, 2)
			close(hold)
			if e1, e2 := <-first, <-second; !errors.Is(e1, broken) || !errors.Is(e2, broken) {
				t.Fatalf("segment %d sync %v: %v and %v, want both to fail", segment, inSync, e1, e2)
			}
			fail.Store(false)
			if err := <-goWrite(l, 3); err != nil {
				t.Fatal(err)
			}
			mustHoldWrites(t, l, 0, 3)
			l.close()
			l2, err := openFrameLog(dir, db, 0)
			if err != nil {
				t.Fatal(err)
			}
			mustHoldWrites(t, l2, 0, 3)
			l2.close()
		}
	}
}

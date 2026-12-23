// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// EnvFrameLogGroup is N42_FRAME_LOG_GROUP (perf branches only, default off).
//
// At 1,304,000 transactions a block the frame log takes 163 MB a block and
// is the slowest serial step of node0: copy 46 ms, data sync 59 ms and index
// 9 ms, all under one mutex, against a block period of 113 ms. With the
// switch on, a write only RESERVES its place under the mutex and copies its
// data beside the others. One writer then syncs and indexes for every write
// at the front of the line whose copy is complete.
//
// What a write promises is unchanged: it returns once its frames are synced
// and indexed. That happens strictly in the order of the places:
//   - a write behind a place whose copy is not complete is never reported,
//     even if its own bytes are on the disk already;
//   - the index position never moves over such a gap.
//
// A crash between copy and index can leave a gap (zeros or a torn record)
// with complete records behind it. Nothing at or behind the gap was reported.
// openFrameLog reads the log from the index position, stops at the first
// record that is not complete, and cuts the last segment there. If the gap is
// in an older segment, complete records of the newer one are indexed: more
// frames than were promised, each with a good checksum, never fewer.
//
// The node refuses the switch on a Profile-1 genesis and on chain id 94
// (internal.checkPerfFrameLogGroup).
const EnvFrameLogGroup = "N42_FRAME_LOG_GROUP"

var frameLogGroupOn = parseFrameOptIn(os.Getenv(EnvFrameLogGroup))

// FrameLogGroupOn reports whether N42_FRAME_LOG_GROUP is on.
func FrameLogGroupOn() bool { return frameLogGroupOn }

// SetFrameLogGroupForTest switches N42_FRAME_LOG_GROUP and returns the
// restore.
func SetFrameLogGroupForTest(on bool) func() {
	prev := frameLogGroupOn
	frameLogGroupOn = on
	return func() { frameLogGroupOn = prev }
}

// Test hooks: the copy into a reserved place and the data sync.
var (
	frameLogGroupCopy = frameLogWriteVec
	frameLogGroupSync = frameLogSyncMaybe
)

// frameLogPlace is one write in line. All fields but the first five are
// guarded by l.mu.
type frameLogPlace struct {
	f         *os.File
	seg       uint32
	base, end int64
	locs      []frameLogWriteLoc

	copied bool
	done   bool
	err    error
}

// frameLogLine is the line of reserved places, guarded by l.mu. l.off is the
// end of the last RESERVED place; durSeg and durOff are the end of the last
// one that is synced and indexed.
type frameLogLine struct {
	places  []*frameLogPlace
	syncing bool  // one writer syncs and indexes with l.mu released
	failed  error // set until every copy in line has ended; no new place
	durSeg  uint32
	durOff  int64
	retired []*os.File // rolled segments that places may still use
}

// writeGroup is write with N42_FRAME_LOG_GROUP.
func (l *frameLog) writeGroup(ctx context.Context, hashes []types.Hash, raws [][]byte, times *FrameWriteTimes) error {
	t0 := time.Now()
	if times != nil {
		defer func() { times.Whole = time.Since(t0) }()
	}
	recs, err := buildFrameLogRecords(hashes, raws)
	if err != nil || len(recs.locs) == 0 {
		return err
	}
	tLock := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	p, err := l.reservePlaceLocked(recs, times)
	if err != nil {
		return err
	}
	l.mu.Unlock()
	tCopy := time.Now()
	err = frameLogGroupCopy(p.f, recs.iov, p.base)
	tWait := time.Now()
	l.mu.Lock()

	p.copied, p.err = true, err
	l.lineCond.Broadcast()
	for !p.done {
		if !l.commitLineLocked(ctx) && !p.done {
			l.lineCond.Wait()
		}
	}
	if times != nil {
		// Sync is the whole wait until the frames are durable and indexed,
		// the line in front of this write included.
		times.Encode, times.Bytes = tLock.Sub(t0), recs.size
		times.LockWait = tCopy.Sub(tLock) - times.Roll
		times.Write, times.Sync = tWait.Sub(tCopy), time.Since(tWait)
		times.IO = times.Write + times.Sync
	}
	return p.err
}

// reservePlaceLocked takes the next recs.size bytes of the log.
func (l *frameLog) reservePlaceLocked(recs *frameLogRecords, times *FrameWriteTimes) (*frameLogPlace, error) {
	for l.line.failed != nil {
		l.lineCond.Wait()
	}
	if l.f == nil {
		return nil, errors.New("frame log is closed")
	}
	if len(l.line.places) == 0 && !l.line.syncing {
		l.line.durSeg, l.line.durOff = l.seg, l.off
	}
	if l.off > 0 && l.off+recs.size > frameLogSegmentBytes {
		tRoll := time.Now()
		err := l.roll()
		if times != nil {
			times.Roll = time.Since(tRoll)
		}
		if err != nil {
			return nil, err
		}
	}
	p := &frameLogPlace{f: l.f, seg: l.seg, base: l.off, end: l.off + recs.size, locs: recs.locs}
	l.off = p.end
	l.line.places = append(l.line.places, p)
	l.startPreallocLocked()
	return p, nil
}

// commitLineLocked does the next piece of work at the front of the line, if
// there is any and nobody else does it: it syncs and indexes the places whose
// copy is complete, or clears the line after a failure. It releases l.mu for
// the sync and reports whether it did something.
func (l *frameLog) commitLineLocked(ctx context.Context) bool {
	line := &l.line
	if line.syncing || len(line.places) == 0 {
		return false
	}
	if line.failed != nil {
		return l.clearLineLocked()
	}
	n := 0
	for n < len(line.places) && line.places[n].copied && line.places[n].err == nil {
		n++
	}
	if n == 0 {
		if first := line.places[0]; first.copied {
			line.failed = first.err
			return l.clearLineLocked()
		}
		return false
	}
	batch := line.places[:n:n] // stays the front: only this call shortens the line
	line.syncing = true
	l.mu.Unlock()
	var err error
	for i, p := range batch {
		if i+1 < n && batch[i+1].f == p.f {
			continue // one sync covers all places of a file
		}
		if err = frameLogGroupSync(p.f); err != nil {
			break
		}
	}
	l.mu.Lock()
	line.syncing = false
	i := 0
	for i < n && err == nil {
		// One index transaction for the places of one segment.
		first, j := batch[i], i
		var locs []frameLogWriteLoc
		for ; j < n && batch[j].seg == first.seg; j++ {
			for _, c := range batch[j].locs {
				c.rel += batch[j].base - first.base
				locs = append(locs, c)
			}
		}
		end := batch[j-1].end
		// Not the caller's own end of life: the places of others are in here.
		if err = l.updateIndex(context.WithoutCancel(ctx), first.seg, first.base, end, locs, nil, time.Now()); err != nil {
			break
		}
		if l.flat {
			for _, c := range locs {
				l.segHashes[first.seg] = append(l.segHashes[first.seg], c.h)
			}
		}
		line.durSeg, line.durOff = first.seg, end
		for ; i < j; i++ {
			batch[i].done = true
		}
	}
	line.places = line.places[i:]
	if err != nil {
		line.failed = err
		l.clearLineLocked()
	}
	l.closeRetiredLocked()
	l.lineCond.Broadcast()
	return true
}

// clearLineLocked ends every write in line with line.failed, once all their
// copies have ended (false until then), and gives their places free again: the
// next write starts at the end of the last durable one.
func (l *frameLog) clearLineLocked() bool {
	line := &l.line
	for _, p := range line.places {
		if !p.copied {
			return false
		}
	}
	for _, p := range line.places {
		p.done, p.err = true, fmt.Errorf("frame log: a write in line failed: %w", line.failed)
	}
	line.places, line.failed = nil, nil
	if l.seg == line.durSeg {
		l.off = line.durOff
	} else {
		l.off = 0 // this segment began behind the last durable place
	}
	l.closeRetiredLocked()
	l.lineCond.Broadcast()
	return true
}

// retireSegmentLocked closes a rolled segment's file now or, if a place still
// uses it, later.
func (l *frameLog) retireSegmentLocked(f *os.File) {
	l.line.retired = append(l.line.retired, f)
	l.closeRetiredLocked()
}

func (l *frameLog) closeRetiredLocked() {
	kept := l.line.retired[:0]
	for _, f := range l.line.retired {
		used := false
		for _, p := range l.line.places {
			used = used || p.f == f
		}
		if used {
			kept = append(kept, f)
		} else {
			f.Close()
		}
	}
	l.line.retired = kept
}

// drainLineLocked waits until no write is in line.
func (l *frameLog) drainLineLocked() {
	for len(l.line.places) > 0 || l.line.syncing {
		l.lineCond.Wait()
	}
}

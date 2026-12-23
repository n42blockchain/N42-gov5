// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package rawdb

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// The frame log (N42_FRAME_LOG, r81a).
//
// Frames are immutable blobs named by their hash, ~52 KB each and ~34 MB a
// block at 326,000 transactions. In the MDBX frame store that is 650 random
// inserts of overflow values per block; one such transaction held the store
// 100-140 ms (E1N26 runs 49-51), which is the block period at 3M TPS, and
// seven stores kept one NVMe 85-90% busy at 2.4 GB/s.
//
// With a frame log the frame data of a write is appended to a segment file
// in one write and made durable with one data sync. The frame store keeps
// only an index row per frame (segment, offset, length) in FrameLogIndex,
// committed without its own sync, together with the log position it covers.
// The index is derived data: on open the log is scanned from the recorded
// position, the index rows of complete records are put again and a torn
// tail is cut off. A frame is durable when its append is synced, which is
// what WriteFramesToStore promises.
//
// Record: magic(4) | data length(4, LE) | hash(32) | CRC-32C of data(4) | data.

const (
	frameLogMagic      = 0x4e343246 // "N42F"
	frameLogHeaderSize = 4 + 4 + types.HashLength + 4
	frameLogLocSize    = 4 + 8 + 4
	frameLogMaxFrame   = 64 << 20
)

// frameLogSegmentBytes is the size at which a new segment starts.
var frameLogSegmentBytes int64 = 1 << 30

var frameLogPosKey = []byte("logpos")

var frameLogCRC = crc32.MakeTable(crc32.Castagnoli)

// FrameLogIndexTables adds the frame log's index table to a frame store.
func FrameLogIndexTables(cfg kv.TableCfg) kv.TableCfg {
	cfg[modules.FrameLogIndex] = kv.TableCfgItem{}
	return cfg
}

type frameLog struct {
	dir string
	db  kv.RwDB
	// keepSegments > 0 deletes segments older than the newest keepSegments
	// (BENCH ONLY, N42_FRAME_LOG_KEEP_SEGMENTS).
	keepSegments int

	mu  sync.Mutex // the writer: seg, f, off, buf, pre
	seg uint32
	f   *os.File
	off int64
	buf []byte
	// pre: the next segment's file, created and preallocated on its own
	// goroutine once the current segment is half full, so that the roll
	// under mu only swaps the handles (nil: none started for seg+1).
	pre *frameLogPrealloc
	// bg: the preallocations and segment deletions in flight (close waits).
	bg sync.WaitGroup

	rmu     sync.RWMutex
	readers map[uint32]*os.File

	// flat (N42_FRAME_INDEX_FLAT, with keepSegments > 0): the index rows of
	// frames in a dropped segment are deleted, a few per write, so the index
	// holds about keepSegments segments' rows and its per-write cost stays
	// flat through a run (l.mu guards segHashes and pruneQ).
	flat      bool
	segHashes map[uint32][]types.Hash
	pruneQ    []frameLogPruneItem

	// line and lineCond (on mu) serve N42_FRAME_LOG_GROUP.
	line     frameLogLine
	lineCond *sync.Cond
}

// frameLogPruneItem is an index row to delete if it still names seg.
type frameLogPruneItem struct {
	h   types.Hash
	seg uint32
}

// frameIndexFlatOn is N42_FRAME_INDEX_FLAT (default off; "1", "true", "on"
// or "yes" enables). It only acts with a segment retention
// (N42_FRAME_LOG_KEEP_SEGMENTS, BENCH ONLY): without one no segment is
// dropped and every index row stays live.
var frameIndexFlatOn = parseFrameOptIn(os.Getenv("N42_FRAME_INDEX_FLAT"))

func parseFrameOptIn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// SetFrameIndexFlatForTest switches N42_FRAME_INDEX_FLAT for logs opened
// afterwards and returns the restore.
func SetFrameIndexFlatForTest(on bool) func() {
	prev := frameIndexFlatOn
	frameIndexFlatOn = on
	return func() { frameIndexFlatOn = prev }
}

// frameIndexPruneMin is the least number of dropped rows a write deletes
// when any are pending; a write deletes up to twice its own rows, so the
// backlog of a dropped segment clears within half a segment of writes.
const frameIndexPruneMin = 512

// frameIndexPruned counts the index rows a FLAT index deleted.
var frameIndexPruned atomic.Uint64

// FrameIndexPruneStats returns the index rows deleted by a FLAT index since
// start and the rows still waiting.
func FrameIndexPruneStats() (pruned uint64, pending int) {
	pruned = frameIndexPruned.Load()
	if h := frameStore.Load(); h != nil && h.log != nil {
		h.log.mu.Lock()
		pending = len(h.log.pruneQ)
		h.log.mu.Unlock()
	}
	return pruned, pending
}

// frameLogPrealloc is the next segment being made ready off the writer's
// mutex. f and err are set before done closes.
type frameLogPrealloc struct {
	seg  uint32
	done chan struct{}
	f    *os.File
	err  error
}

// Segment rolls since start, those that took a preallocated file, and the
// time the last one held the writer's mutex.
var frameLogRolls, frameLogRollsPre atomic.Uint64
var frameLogLastRollNanos atomic.Int64

// FrameLogRollStats returns the duration of the last segment roll under the
// frame log's mutex (µs), the rolls since start and how many of them took a
// segment preallocated in the background.
func FrameLogRollStats() (lastUs int64, rolls, preallocated uint64) {
	return frameLogLastRollNanos.Load() / 1e3, frameLogRolls.Load(), frameLogRollsPre.Load()
}

// FrameWriteTimes splits one frame log write: the wait for the log's mutex,
// the append and its data sync, the index update, and the segment roll it
// did (zero for a write that did not roll, or without a frame log).
//
// The finer split (r94a): Encode is the record build under the mutex
// (headers, CRC-32C and the copy of the frame data into the write buffer);
// IO = Write + Sync; Index = IdxBegin (the frame store's write lock) +
// IdxPut + IdxCommit; Whole is the call from entry to return, so Whole - LockWait
// - Encode - Roll - IO - Index is what is left unaccounted. Bytes is the
// appended volume.
type FrameWriteTimes struct {
	LockWait, IO, Index, Roll time.Duration

	Encode, Write, Sync         time.Duration
	IdxBegin, IdxPut, IdxCommit time.Duration
	// IdxPrune is the part of IdxPut that deleted a FLAT index's dropped
	// rows, IdxPruned how many it deleted.
	IdxPrune  time.Duration
	IdxPruned int
	Whole     time.Duration
	Bytes     int64
}

func frameLogSegmentName(seg uint32) string { return fmt.Sprintf("frames-%08d.log", seg) }

func frameLogSegments(dir string) ([]uint32, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var segs []uint32
	for _, e := range entries {
		var n uint32
		if _, err := fmt.Sscanf(e.Name(), "frames-%08d.log", &n); err == nil && e.Name() == frameLogSegmentName(n) {
			segs = append(segs, n)
		}
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i] < segs[j] })
	return segs, nil
}

func encodeFrameLogPos(seg uint32, off int64) []byte {
	v := make([]byte, 12)
	binary.LittleEndian.PutUint32(v, seg)
	binary.LittleEndian.PutUint64(v[4:], uint64(off))
	return v
}

func encodeFrameLogLoc(seg uint32, off int64, n int) []byte {
	v := make([]byte, frameLogLocSize)
	binary.LittleEndian.PutUint32(v, seg)
	binary.LittleEndian.PutUint64(v[4:], uint64(off))
	binary.LittleEndian.PutUint32(v[12:], uint32(n))
	return v
}

// openFrameLog opens (creating it if needed) the frame log in dir with its
// index in db, and brings the index up to the end of the log.
func openFrameLog(dir string, db kv.RwDB, keepSegments int) (*frameLog, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	l := &frameLog{dir: dir, db: db, keepSegments: keepSegments, readers: make(map[uint32]*os.File)}
	l.lineCond = sync.NewCond(&l.mu)
	if frameIndexFlatOn && keepSegments > 0 {
		l.flat = true
		l.segHashes = make(map[uint32][]types.Hash)
		log.Info("frame log index: FLAT (N42_FRAME_INDEX_FLAT), rows of dropped segments are deleted", "keepSegments", keepSegments)
	}
	segs, err := frameLogSegments(dir)
	if err != nil {
		return nil, err
	}
	var posSeg uint32
	var posOff int64
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		v, err := tx.GetOne(modules.FrameLogIndex, frameLogPosKey)
		if err != nil || len(v) != 12 {
			return err
		}
		posSeg, posOff = binary.LittleEndian.Uint32(v), int64(binary.LittleEndian.Uint64(v[4:]))
		return nil
	}); err != nil {
		return nil, err
	}
	// Recover: index the complete records after the recorded position.
	endSeg, endOff := posSeg, posOff
	if len(segs) > 0 && segs[len(segs)-1] < posSeg {
		// The index is ahead of the files (segments were removed): start a
		// new segment after it rather than reuse a number the index names.
		endSeg, endOff = posSeg+1, 0
	}
	err = db.Update(context.Background(), func(tx kv.RwTx) error {
		for i, seg := range segs {
			if seg < posSeg {
				continue
			}
			from := int64(0)
			if seg == posSeg {
				from = posOff
			}
			end, err := scanFrameLogSegment(filepath.Join(dir, frameLogSegmentName(seg)), from, func(h types.Hash, off int64, n int) error {
				return tx.Put(modules.FrameLogIndex, h[:], encodeFrameLogLoc(seg, off, n))
			})
			if err != nil {
				return err
			}
			endSeg, endOff = seg, end
			if i == len(segs)-1 {
				// Cut a torn tail so the next append starts on a record edge.
				if err := os.Truncate(filepath.Join(dir, frameLogSegmentName(seg)), end); err != nil {
					return err
				}
			}
		}
		return tx.Put(modules.FrameLogIndex, frameLogPosKey, encodeFrameLogPos(endSeg, endOff))
	})
	if err != nil {
		return nil, fmt.Errorf("frame log recovery: %w", err)
	}
	if err := l.openSegment(endSeg, endOff); err != nil {
		return nil, err
	}
	return l, nil
}

// scanFrameLogSegment calls fn for every complete record from offset from
// and returns the offset after the last one.
func scanFrameLogSegment(path string, from int64, fn func(h types.Hash, dataOff int64, n int) error) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := st.Size()
	if from > size {
		return size, nil
	}
	off := from
	var hdr [frameLogHeaderSize]byte
	var data []byte
	for off+frameLogHeaderSize <= size {
		if _, err := f.ReadAt(hdr[:], off); err != nil {
			break
		}
		if binary.BigEndian.Uint32(hdr[:]) != frameLogMagic {
			break
		}
		n := int(binary.LittleEndian.Uint32(hdr[4:]))
		if n <= 0 || n > frameLogMaxFrame || off+frameLogHeaderSize+int64(n) > size {
			break
		}
		if cap(data) < n {
			data = make([]byte, n)
		}
		data = data[:n]
		if _, err := f.ReadAt(data, off+frameLogHeaderSize); err != nil {
			break
		}
		if crc32.Checksum(data, frameLogCRC) != binary.LittleEndian.Uint32(hdr[8+types.HashLength:]) {
			break
		}
		var h types.Hash
		copy(h[:], hdr[8:])
		if err := fn(h, off+frameLogHeaderSize, n); err != nil {
			return 0, err
		}
		off += frameLogHeaderSize + int64(n)
	}
	return off, nil
}

func (l *frameLog) openSegment(seg uint32, off int64) error {
	f, err := os.OpenFile(filepath.Join(l.dir, frameLogSegmentName(seg)), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if off == 0 {
		l.prepareSegment(f)
	}
	l.seg, l.f, l.off = seg, f, off
	return nil
}

// prepareSegment reserves a new segment's blocks and makes its directory
// entry durable (a new file is durable only once its entry is).
func (l *frameLog) prepareSegment(f *os.File) {
	frameLogPreallocate(f, frameLogSegmentBytes)
	if d, err := os.Open(l.dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// startPreallocLocked starts making the next segment ready once the current
// one is half full (l.mu held). The file is created under its final name
// with its size left at zero: a crash leaves an empty last segment, which
// recovery scans to offset 0 and appends to (openFrameLog). It is created
// exclusively; a name that exists already is left to the roll's inline
// path.
func (l *frameLog) startPreallocLocked() {
	if l.pre != nil || l.off*2 < frameLogSegmentBytes {
		return
	}
	pre := &frameLogPrealloc{seg: l.seg + 1, done: make(chan struct{})}
	l.pre = pre
	path := filepath.Join(l.dir, frameLogSegmentName(pre.seg))
	l.bg.Add(1)
	go func() {
		defer l.bg.Done()
		defer close(pre.done)
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			pre.err = err
			return
		}
		l.prepareSegment(f)
		pre.f = f
	}()
}

// write appends the frames with data and returns once they are durable and
// indexed; times, when set, receives the write's split.
func (l *frameLog) write(ctx context.Context, hashes []types.Hash, raws [][]byte, times *FrameWriteTimes) error {
	if frameLogGroupOn {
		return l.writeGroup(ctx, hashes, raws, times)
	}
	if frameLogLeanLockOn {
		return l.writeLean(ctx, hashes, raws, times)
	}
	tLock := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if times != nil {
		defer func() { times.Whole = time.Since(tLock) }()
	}
	tEnc := time.Now()
	if times != nil {
		times.LockWait = tEnc.Sub(tLock)
	}
	if l.f == nil {
		return errors.New("frame log is closed")
	}
	buf := l.buf[:0]
	locs := make([]frameLogWriteLoc, 0, len(hashes))
	for i, h := range hashes {
		if i >= len(raws) || len(raws[i]) == 0 {
			continue
		}
		raw := raws[i]
		if len(raw) > frameLogMaxFrame {
			return fmt.Errorf("frame %s is %d bytes, over the frame log's record limit", h.Hex(), len(raw))
		}
		var hdr [frameLogHeaderSize]byte
		binary.BigEndian.PutUint32(hdr[:], frameLogMagic)
		binary.LittleEndian.PutUint32(hdr[4:], uint32(len(raw)))
		copy(hdr[8:], h[:])
		binary.LittleEndian.PutUint32(hdr[8+types.HashLength:], crc32.Checksum(raw, frameLogCRC))
		buf = append(buf, hdr[:]...)
		locs = append(locs, frameLogWriteLoc{h: h, rel: int64(len(buf)), n: len(raw)})
		buf = append(buf, raw...)
	}
	l.buf = buf
	if times != nil {
		times.Encode = time.Since(tEnc)
		times.Bytes = int64(len(buf))
	}
	if len(locs) == 0 {
		return nil
	}
	return l.appendLocked(ctx, int64(len(buf)), func(f *os.File, off int64) error {
		_, err := f.WriteAt(buf, off)
		return err
	}, locs, times)
}

// appendLocked appends one write of size bytes at the log's end (l.mu
// held): it rolls the segment when the write does not fit, writes the
// records with writeAt, syncs them and indexes locs.
func (l *frameLog) appendLocked(ctx context.Context, size int64, writeAt func(f *os.File, off int64) error,
	locs []frameLogWriteLoc, times *FrameWriteTimes) error {
	if l.off > 0 && l.off+size > frameLogSegmentBytes {
		tRoll := time.Now()
		err := l.roll()
		if times != nil {
			times.Roll = time.Since(tRoll)
		}
		if err != nil {
			return err
		}
	}
	tIO := time.Now()
	if err := writeAt(l.f, l.off); err != nil {
		return err
	}
	tSync := time.Now()
	if err := frameLogSyncMaybe(l.f); err != nil {
		return err
	}
	seg, base := l.seg, l.off
	end := base + size
	tIdx := time.Now()
	if times != nil {
		times.Write = tSync.Sub(tIO)
		times.Sync = tIdx.Sub(tSync)
		times.IO = tIdx.Sub(tIO)
		defer func() { times.Index = time.Since(tIdx) }()
	}
	if err := l.updateIndex(ctx, seg, base, end, locs, times, tIdx); err != nil {
		return err
	}
	if l.flat {
		hs := l.segHashes[seg]
		for _, c := range locs {
			hs = append(hs, c.h)
		}
		l.segHashes[seg] = hs
	}
	l.off = end
	l.startPreallocLocked()
	return nil
}

// frameLogWriteLoc is one appended record: its hash, the data's offset
// relative to the write's start and its length.
type frameLogWriteLoc struct {
	h   types.Hash
	rel int64
	n   int
}

// updateIndex puts the index rows of one write and the log position they
// cover (l.mu held). The index needs no sync of its own: it is rebuilt from
// the log.
func (l *frameLog) updateIndex(ctx context.Context, seg uint32, base, end int64, locs []frameLogWriteLoc, times *FrameWriteTimes, tIdx time.Time) error {
	var tIn, tPut time.Time
	var dPrune time.Duration
	nPrune, pruned := 0, 0
	if l.flat && len(l.pruneQ) > 0 {
		nPrune = 2 * len(locs)
		if nPrune < frameIndexPruneMin {
			nPrune = frameIndexPruneMin
		}
		if nPrune > len(l.pruneQ) {
			nPrune = len(l.pruneQ)
		}
	}
	err := l.db.UpdateNosync(kv.WithRwTag(ctx, "frameIndex"), func(tx kv.RwTx) error {
		tIn = time.Now()
		pruned = 0
		if nPrune > 0 {
			// Rows of a dropped segment whose frame was not written again
			// since: a read of them finds no file either way.
			for _, p := range l.pruneQ[:nPrune] {
				v, err := tx.GetOne(modules.FrameLogIndex, p.h[:])
				if err != nil {
					return err
				}
				if len(v) != frameLogLocSize || binary.LittleEndian.Uint32(v) != p.seg {
					continue
				}
				if err := tx.Delete(modules.FrameLogIndex, p.h[:]); err != nil {
					return err
				}
				pruned++
			}
			dPrune = time.Since(tIn)
		}
		for _, c := range locs {
			if err := tx.Put(modules.FrameLogIndex, c.h[:], encodeFrameLogLoc(seg, base+c.rel, c.n)); err != nil {
				return err
			}
		}
		if err := tx.Put(modules.FrameLogIndex, frameLogPosKey, encodeFrameLogPos(seg, end)); err != nil {
			return err
		}
		tPut = time.Now()
		return nil
	})
	if times != nil && !tPut.IsZero() {
		times.IdxBegin = tIn.Sub(tIdx)
		times.IdxPut = tPut.Sub(tIn)
		times.IdxCommit = time.Since(tPut)
		times.IdxPrune, times.IdxPruned = dPrune, pruned
	}
	if err == nil && nPrune > 0 {
		if l.pruneQ = l.pruneQ[nPrune:]; len(l.pruneQ) == 0 {
			l.pruneQ = nil
		}
		frameIndexPruned.Add(uint64(pruned))
	}
	return err
}

// roll starts the next segment (l.mu held). The index position moves with
// the next write; recovery scans a finished segment to its end either way.
//
// The next segment normally comes preallocated (startPreallocLocked): the
// roll then only swaps the file handles. One still being prepared is waited
// for (it does what the inline path would); without one, or when it failed,
// the segment is created and preallocated here as before. The dropped
// segment of the bench-only retention is deleted on its own goroutine: a
// crash before that leaves it on disk below the index position, where
// recovery never scans.
func (l *frameLog) roll() error {
	t0 := time.Now()
	old, oldSeg := l.f, l.seg
	next := l.seg + 1
	pre := l.pre
	l.pre = nil
	var f *os.File
	if pre != nil {
		<-pre.done
		if pre.seg == next && pre.err == nil {
			f = pre.f
		} else if pre.f != nil {
			pre.f.Close()
		}
	}
	if f != nil {
		l.seg, l.f, l.off = next, f, 0
		frameLogRollsPre.Add(1)
	} else if err := l.openSegment(next, 0); err != nil {
		l.seg, l.f = oldSeg, old
		return err
	}
	l.retireSegmentLocked(old)
	if l.keepSegments > 0 && next >= uint32(l.keepSegments) {
		drop := next - uint32(l.keepSegments)
		if l.flat {
			// The dropped segment's rows (and those of any older one this
			// process wrote) go to the prune queue.
			for seg, hs := range l.segHashes {
				if seg > drop {
					continue
				}
				for _, h := range hs {
					l.pruneQ = append(l.pruneQ, frameLogPruneItem{h: h, seg: seg})
				}
				delete(l.segHashes, seg)
			}
		}
		l.bg.Add(1)
		go func() {
			defer l.bg.Done()
			l.rmu.Lock()
			if r := l.readers[drop]; r != nil {
				r.Close()
				delete(l.readers, drop)
			}
			l.rmu.Unlock()
			_ = os.Remove(filepath.Join(l.dir, frameLogSegmentName(drop)))
		}()
	}
	took := time.Since(t0)
	frameLogRolls.Add(1)
	frameLogLastRollNanos.Store(int64(took))
	log.Info("frame log segment rolled", "seg", next, "rollUs", took.Microseconds(), "preallocated", f != nil)
	return nil
}

func (l *frameLog) reader(seg uint32) *os.File {
	l.rmu.RLock()
	f := l.readers[seg]
	l.rmu.RUnlock()
	if f != nil {
		return f
	}
	l.rmu.Lock()
	defer l.rmu.Unlock()
	if f = l.readers[seg]; f != nil {
		return f
	}
	f, err := os.Open(filepath.Join(l.dir, frameLogSegmentName(seg)))
	if err != nil {
		return nil // removed segment: the frame is not held
	}
	l.readers[seg] = f
	return f
}

// read returns the frames of hashes the log holds (nil entries for the
// others).
func (l *frameLog) read(hashes []types.Hash) ([][]byte, error) {
	out := make([][]byte, len(hashes))
	type loc struct {
		seg uint32
		off int64
		n   int
	}
	locs := make([]loc, len(hashes))
	if err := l.db.View(context.Background(), func(tx kv.Tx) error {
		for i, h := range hashes {
			v, err := tx.GetOne(modules.FrameLogIndex, h[:])
			if err != nil {
				return err
			}
			if len(v) == frameLogLocSize {
				locs[i] = loc{binary.LittleEndian.Uint32(v), int64(binary.LittleEndian.Uint64(v[4:])), int(binary.LittleEndian.Uint32(v[12:]))}
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for i, c := range locs {
		if c.n == 0 {
			continue
		}
		f := l.reader(c.seg)
		if f == nil {
			continue
		}
		data := make([]byte, c.n)
		if _, err := f.ReadAt(data, c.off); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) {
				continue // cut or removed under the reader: not held
			}
			return nil, fmt.Errorf("frame log: reading frame %s: %w", hashes[i].Hex(), err)
		}
		out[i] = data
	}
	return out, nil
}

func (l *frameLog) close() {
	l.mu.Lock()
	l.drainLineLocked()
	if l.f != nil {
		l.f.Close()
		l.f = nil
	}
	if pre := l.pre; pre != nil {
		// Never written: removed, so a reopen appends to the current
		// segment as before (a crash leaves it empty, which recovery
		// tolerates).
		l.pre = nil
		<-pre.done
		if pre.f != nil {
			pre.f.Close()
			_ = os.Remove(filepath.Join(l.dir, frameLogSegmentName(pre.seg)))
		}
	}
	l.mu.Unlock()
	l.bg.Wait()
	l.rmu.Lock()
	for seg, f := range l.readers {
		f.Close()
		delete(l.readers, seg)
	}
	l.rmu.Unlock()
}

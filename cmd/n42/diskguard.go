// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The disk guard (--data.minfreedisk). When the data directory's file system
// is below the limit in two readings in a row, signing is latched, the reason
// is written to stop_reason.txt, and the node stops in the ordinary way. No
// start reads that file as a condition.

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

const (
	stopReasonName = "stop_reason.txt"
	stopReasonSize = 4096

	diskGuardInterval = 5 * time.Second
	diskWarnEvery     = 10 * time.Minute
	diskMuteEvery     = time.Minute
	// What the reason file and the STOPPED line get together before the
	// teardown begins without them.
	diskReasonWait = 10 * time.Second
	// A start wants this much above the limit, so that a supervisor does not
	// start a node that stops again at once.
	diskStartMargin = 1 << 30
)

// freeSpaceFunc returns the bytes free for this user on the file system of path.
type freeSpaceFunc func(path string) (uint64, error)

type diskGuard struct {
	dir    string
	logDir string // warned about only, and only if on another device
	limit  uint64

	interval, warnEvery, muteEvery time.Duration
	reasonWait                     time.Duration

	free       freeSpaceFunc
	sameDevice func(a, b string) bool

	latch             func()
	evidenceUnwritten func() bool
	height, view      func() uint64
	teardown          func()

	reason *os.File
	sync   func(*os.File) error
	stderr io.Writer

	warned, logWarned time.Time
}

func newDiskGuard(dir string, limit uint64) *diskGuard {
	return &diskGuard{
		dir: dir, logDir: filepath.Join(dir, "log"), limit: limit,
		interval: diskGuardInterval, warnEvery: diskWarnEvery, muteEvery: diskMuteEvery, reasonWait: diskReasonWait,
		free: getFreeDiskSpace, sameDevice: sameDevice,
		latch: func() {}, evidenceUnwritten: func() bool { return false },
		height: func() uint64 { return 0 }, view: func() uint64 { return 0 },
		teardown: func() {},
		sync:     (*os.File).Sync, stderr: os.Stderr,
	}
}

func stoppedLine(path string, free, limit uint64) string {
	return fmt.Sprintf("STOPPED: disk space: %s has %s free, limit %s; make room and start again, nothing else",
		path, types.StorageSize(free), types.StorageSize(limit))
}

// refuseLowDisk is the check of a start. It runs before anything in the data
// directory is created or changed, and asks the nearest existing parent when
// the directory is not there yet.
func refuseLowDisk(dir string, limit uint64, free freeSpaceFunc, stderr io.Writer) error {
	if limit == 0 || dir == "" {
		return nil
	}
	at := dir
	for {
		if _, err := os.Stat(at); !errors.Is(err, fs.ErrNotExist) || filepath.Dir(at) == at {
			break
		}
		at = filepath.Dir(at)
	}
	n, err := free(at)
	if err != nil {
		log.Warn("Failed to get free disk space", "path", at, "err", err)
		return nil
	}
	if n >= limit+diskStartMargin {
		return nil
	}
	fmt.Fprintln(stderr, stoppedLine(dir, n, limit))
	return fmt.Errorf("start refused: a start needs %s more than the disk limit", types.StorageSize(diskStartMargin))
}

// reasonBlock pads text to the size the reason file keeps.
func reasonBlock(text string) []byte {
	if len(text) > stopReasonSize {
		text = text[:stopReasonSize]
	}
	return []byte(text + strings.Repeat("\n", stopReasonSize-len(text)))
}

// prepare makes the reason file with all its bytes allocated, so that writing
// the reason later needs no new space.
func (g *diskGuard) prepare(pid int) error {
	f, err := os.OpenFile(filepath.Join(g.dir, stopReasonName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	text := "running since " + time.Now().UTC().Format(time.RFC3339) + ", pid " + strconv.Itoa(pid) + "\n"
	_, err = f.WriteAt(reasonBlock(text), 0)
	if err = errors.Join(err, f.Truncate(stopReasonSize), f.Sync()); err != nil {
		return errors.Join(err, f.Close())
	}
	g.reason = f
	if d, err := os.Open(g.dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// run reads the free space until the node has to stop or quit is closed. Only
// this goroutine asks the file system, so one that hangs holds nothing else.
func (g *diskGuard) run(quit <-chan struct{}) {
	low := 0
	for {
		n, err := g.free(g.dir)
		switch {
		case err != nil:
			low = 0
			log.Warn("Failed to get free disk space", "path", g.dir, "err", err)
		case n < g.limit:
			low++
		default:
			low = 0
		}
		if low >= 2 {
			g.stop(n, quit)
			return
		}
		if err == nil && n/4 < g.limit && time.Since(g.warned) >= g.warnEvery {
			g.warned = time.Now()
			log.Warn("Disk space is running low", "path", g.dir, "freeBytes", n, "limitBytes", g.limit)
		}
		g.checkLogDir()
		select {
		case <-quit:
			return
		case <-time.After(g.interval):
		}
	}
}

func (g *diskGuard) checkLogDir() {
	if g.logDir == "" || time.Since(g.logWarned) < g.warnEvery {
		return
	}
	if _, err := os.Stat(g.logDir); err != nil || g.sameDevice(g.dir, g.logDir) {
		return
	}
	if n, err := g.free(g.logDir); err == nil && n/4 < g.limit {
		g.logWarned = time.Now()
		log.Warn("Disk space of the log directory is running low", "path", g.logDir, "freeBytes", n, "limitBytes", g.limit)
	}
}

// stop latches signing, then writes why, then tears the node down. While
// evidence of a fork is held and not on disk the node stays up and mute.
func (g *diskGuard) stop(free uint64, quit <-chan struct{}) {
	g.latch()
	var said time.Time
	for g.evidenceUnwritten() {
		if time.Since(said) >= g.muteEvery {
			said = time.Now()
			log.Error("Disk space is low: this node signs nothing, and stays up until the evidence of a fork is on disk",
				"path", g.dir, "freeBytes", free, "limitBytes", g.limit)
		}
		select {
		case <-quit:
			return
		case <-time.After(min(g.interval, g.muteEvery)):
		}
	}
	// Either may hang on a sick disk or a stalled reader of stderr. The file
	// has the larger share, and the line is tried even when it does not end.
	within(g.reasonWait*4/5, func() { g.writeReason(free) })
	line := stoppedLine(g.dir, free, g.limit)
	within(g.reasonWait/5, func() {
		fmt.Fprintln(g.stderr, line)
		log.Error(line)
	})
	g.teardown()
}

// within runs f and returns when it is done, or after d without it.
func within(d time.Duration, f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
	}
}

func (g *diskGuard) writeReason(free uint64) {
	if g.reason == nil {
		return
	}
	text := fmt.Sprintf("time: %s\npath: %s\nfree bytes: %d\nlimit bytes: %d\nheight: %s\nview: %s\n",
		time.Now().UTC().Format(time.RFC3339), g.dir, free, g.limit, askBriefly(g.height), askBriefly(g.view))
	_, err := g.reason.WriteAt(reasonBlock(text), 0)
	if err = errors.Join(err, g.sync(g.reason)); err != nil {
		log.Error("Failed to write the stop reason", "file", g.reason.Name(), "err", err)
	}
}

// askBriefly asks for a number that may sit behind a lock, and gives up after
// a second: the stop does not wait for whoever holds it.
func askBriefly(ask func() uint64) string {
	answer := make(chan uint64, 1)
	go func() { answer <- ask() }()
	select {
	case n := <-answer:
		return strconv.FormatUint(n, 10)
	case <-time.After(time.Second):
		return "unknown"
	}
}

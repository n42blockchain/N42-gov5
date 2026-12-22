// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build linux

package internal

import (
	"runtime"

	"golang.org/x/sys/unix"
)

// lowerThreadPriority pins the calling goroutine to its OS thread and gives
// that thread nice 19, so the history backfill only uses CPU the import and
// consensus goroutines leave idle. The thread is never unlocked: it exits
// with the goroutine, taking its priority with it.
func lowerThreadPriority() {
	runtime.LockOSThread()
	_ = unix.Setpriority(unix.PRIO_PROCESS, unix.Gettid(), 19)
}

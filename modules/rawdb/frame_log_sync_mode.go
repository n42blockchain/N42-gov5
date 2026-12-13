// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"os"
	"strconv"
	"strings"
	"sync/atomic"
)

// perf/g5-s2 (RULE-BREAKING, perf branches only).
//
// EnvFrameLogSync is N42_FRAME_LOG_SYNC: "off" skips the frame log's
// fdatasync on every append, "every:k" syncs on every k-th append. Unset (the
// default) syncs on every append, as always. With the switch on, a crash can
// lose frame bodies of blocks that are already committed. The node refuses
// the switch on a Profile-1 genesis or chain id 94 (internal.checkPerfFrameLogSync).
const EnvFrameLogSync = "N42_FRAME_LOG_SYNC"

var (
	frameLogSyncOff   atomic.Bool
	frameLogSyncEvery atomic.Int64 // 0 = every append
	frameLogSyncSeq   atomic.Uint64
)

func init() { SetFrameLogSyncMode(os.Getenv(EnvFrameLogSync)) }

// SetFrameLogSyncMode applies a N42_FRAME_LOG_SYNC value; an unknown value
// leaves the log fully durable.
func SetFrameLogSyncMode(v string) {
	v = strings.ToLower(strings.TrimSpace(v))
	frameLogSyncOff.Store(false)
	frameLogSyncEvery.Store(0)
	switch {
	case v == "off":
		frameLogSyncOff.Store(true)
	case strings.HasPrefix(v, "every:"):
		if k, err := strconv.Atoi(strings.TrimPrefix(v, "every:")); err == nil && k > 1 {
			frameLogSyncEvery.Store(int64(k))
		}
	}
}

// FrameLogSyncReduced reports whether the frame log's fdatasync is weakened,
// and the active setting.
func FrameLogSyncReduced() (bool, string) {
	if frameLogSyncOff.Load() {
		return true, "off"
	}
	if k := frameLogSyncEvery.Load(); k > 1 {
		return true, "every:" + strconv.FormatInt(k, 10)
	}
	return false, ""
}

// frameLogSyncMaybe is frameLogSync under N42_FRAME_LOG_SYNC.
func frameLogSyncMaybe(f *os.File) error {
	if frameLogSyncOff.Load() {
		return nil
	}
	if k := frameLogSyncEvery.Load(); k > 1 && frameLogSyncSeq.Add(1)%uint64(k) != 0 {
		return nil
	}
	return frameLogSync(f)
}

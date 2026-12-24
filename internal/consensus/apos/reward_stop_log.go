// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package apos

import (
	"sync"
	"time"

	"github.com/n42blockchain/N42/log"
)

// rewardStopLogInterval is the least time between two reports of a stopped
// reward calculation: the import tries the block again and again.
const rewardStopLogInterval = time.Minute

var rewardStopLog rewardStopLimiter

type rewardStopLimiter struct {
	mu   sync.Mutex
	last time.Time
}

// allow reports whether a line may be written at now.
func (l *rewardStopLimiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() && now.Sub(l.last) < rewardStopLogInterval {
		return false
	}
	l.last = now
	return true
}

// logRewardStop writes the report; a variable for the tests.
var logRewardStop = func(number uint64, err error) {
	log.Error("Block rewards not computed: this node cannot read one of its own records, and the block waits. "+
		"If this repeats, restore the data directory (docs/QUICKSTART.md, damaged record)", "block", number, "err", err)
}

// reportRewardStop reports that the rewards of a block could not be computed
// from this node's own data. err names the block or the address of the record.
func reportRewardStop(number uint64, err error) {
	if rewardStopLog.allow(time.Now()) {
		logRewardStop(number, err)
	}
}

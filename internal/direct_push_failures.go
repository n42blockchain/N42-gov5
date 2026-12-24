// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/log"
)

// On profile 1 a peer that doesn't take a pushed block resets the stream. That is
// no fault of the leader: it is counted, and a line comes at most once in
// directPushLogEvery.
const directPushLogEvery = time.Minute

var directPushNotTaken = promauto.NewCounter(prometheus.CounterOpts{
	Name: "n42_direct_push_not_taken_total",
	Help: "Pushes of a block on profile 1 that the peer didn't read to the end.",
})

// directPushFailures spaces the lines about pushes that were not taken.
type directPushFailures struct {
	mu    sync.Mutex
	last  time.Time
	since int // since the last line
}

// failed is told that the write of a block of size bytes to pid ended with err.
// Off profile 1, and for a block that is too large to be sent, every one is a
// line.
func (f *directPushFailures) failed(profile1 bool, pid peer.ID, number uint64, size int, err error) {
	if !profile1 || uint64(size) > encoder.MaxBlockChunkSize {
		log.Error("direct-push encode failed", "peer", pid.String()[:12], "number", number, "size", size, "err", err)
		return
	}
	directPushNotTaken.Inc()
	f.mu.Lock()
	f.since++
	n, line := f.since, time.Since(f.last) >= directPushLogEvery
	if line {
		f.last, f.since = time.Now(), 0
	}
	f.mu.Unlock()
	if line {
		log.Warn("direct-push: a peer didn't take the block; it fetches the block when it needs it",
			"peer", pid, "number", number, "size", size, "notTakenSinceLastLine", n, "err", err)
	}
}

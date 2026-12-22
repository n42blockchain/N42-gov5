// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// Package txtailcap limits the unsealed transaction index (txlookup.Tail).
// The tail has no bound of its own: when blocks commit faster than the sealer
// builds segments it grows with the difference. The indexer reports the tail's
// size to a Gate, which publishes one process-wide flag; frame ingest answers
// Busy and the lag build proposes empty blocks while it is set. Block import
// and execution never read it.
//
// It is a leaf package so that ingest and the miner can read the flag without
// importing the indexer.
package txtailcap

import (
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/log"
)

// EnvMaxTx is the limit on the tail in transactions; unset or 0 is off.
const EnvMaxTx = "N42_TXINDEX_TAIL_MAX_TX"

// MaxTxFromEnv reads EnvMaxTx. It returns 0 (off) when unset, and 0 with an
// error when the value is not a non-negative integer.
func MaxTxFromEnv() (int, error) {
	v := os.Getenv(EnvMaxTx)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s=%q is not a transaction count", EnvMaxTx, v)
	}
	return n, nil
}

var limited atomic.Bool

// Limited reports whether the tail is over its limit. One atomic load.
func Limited() bool { return limited.Load() }

// SetLimitedForTest forces the flag and returns the function restoring it.
func SetLimitedForTest(v bool) func() {
	old := limited.Swap(v)
	return func() { limited.Store(old) }
}

// Gate applies the limit with hysteresis: limited from max transactions on,
// free again at or below 75% of max. A nil Gate is the switch off.
type Gate struct {
	max, resume int

	mu      sync.Mutex
	on      bool
	closed  bool
	since   time.Time
	total   time.Duration // finished limited periods
	entries uint64
}

// State is a snapshot of a Gate.
type State struct {
	Limited bool
	Current time.Duration // the running limited period, 0 when free
	Total   time.Duration // all limited time, the running period included
	Entries uint64
}

// New returns a gate for max transactions, or nil when max is not positive.
func New(max int) *Gate {
	if max <= 0 {
		return nil
	}
	return &Gate{max: max, resume: max - max/4}
}

// Max is the mark at which the limit is entered.
func (g *Gate) Max() int { return g.max }

// Resume is the mark at or below which the limit is left.
func (g *Gate) Resume() int { return g.resume }

// Observe re-reads the tail's size and enters or leaves the limited state.
// size is called under the gate's lock, so concurrent observers cannot apply
// an older size after a newer one. Call it per block or per seal, never per
// transaction.
func (g *Gate) Observe(size func() int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	n := size()
	var entered, left bool
	var spent time.Duration
	switch {
	case !g.on && n >= g.max:
		g.on, entered = true, true
		g.since = time.Now()
		g.entries++
		limited.Store(true)
	case g.on && n <= g.resume:
		g.on, left = false, true
		spent = time.Since(g.since)
		g.total += spent
		limited.Store(false)
	}
	total, entries := g.total, g.entries
	g.mu.Unlock()

	if entered {
		log.Warn("txindex tail limit entered: frames answered busy, lag builds empty",
			"tailTxs", n, "max", g.max, "resume", g.resume, "entries", entries, "limitedTotal", total)
	}
	if left {
		log.Info("txindex tail limit left", "tailTxs", n, "spent", spent, "limitedTotal", total, "entries", entries)
	}
}

// State returns the current state.
func (g *Gate) State() State {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := State{Limited: g.on, Total: g.total, Entries: g.entries}
	if g.on {
		s.Current = time.Since(g.since)
		s.Total += s.Current
	}
	return s
}

// Close ends a running limited period, logs the run's totals and clears the
// flag. Later Observe calls do nothing: with no sealer left nothing could
// ever lift the limit again.
func (g *Gate) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.closed = true
	if g.on {
		g.on = false
		g.total += time.Since(g.since)
		limited.Store(false)
	}
	total, entries := g.total, g.entries
	g.mu.Unlock()
	log.Info("txindex tail limit summary", "limitedTotal", total, "entries", entries, "max", g.max)
}

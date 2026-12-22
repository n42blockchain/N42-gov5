// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Pacemaker drives HotStuff view timeouts with exponential backoff.
// Implements the Jolteon-style formula with the AM33 backoff group:
// min(effective_base * 2^floor(consecutive_timeouts / g), max_timeout),
// g = min(f+1, 3), f = floor((n-1)/3) for a committee of n.
// In adaptive mode the effective base tracks max(configured_base,
// 2 * p95 commit latency), preventing premature timeouts while
// retaining responsiveness under healthy network conditions.
//
// Profile 1 (AM45 as amended by AM46 and AM46a): the base is fixed at the
// genesis baseTimeoutMs (no ceil(3I/2) lift any more), and the first timer
// of a view entered by QC or TC is max(entry + timeout(c), anchor + m(c)),
// the AM46 slot anchor plus the AM46a margin (ResetForViewAnchored,
// params.Profile1ViewAnchorMs, params.Profile1AM46aDeadlineMs).
// Re-broadcast arms stay now + base_eff (ResetForView with c = 0).

package hotstuff

import (
	"context"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/n42blockchain/N42/params"
)

// Pacemaker manages view timeouts with exponential backoff (Jolteon-style).
//
// Timeout formula: min(effective_base * 2^floor(consecutive_timeouts / g), max_timeout)
// with g = BackoffGroupSize(n) (AM33). Until SetCommitteeSize is called g = 1.
//
// Adaptive mode: when commit latencies are observed, the effective base timeout
// adapts to max(configured_base, 2 × p95_latency). This prevents premature timeouts
// on slow global networks while keeping fast timeouts locally.
type Pacemaker struct {
	mu sync.RWMutex

	baseTimeout time.Duration
	maxTimeout  time.Duration
	deadline    time.Time

	// Reusable timer to avoid leaking goroutines on rapid view changes.
	timer        *time.Timer
	watchStarted bool
	stopped      bool

	// Adaptive timeout: ring buffer of recent commit latencies.
	recentLatencies []time.Duration
	latencyCursor   uint64

	// committeeSize is the validator-set size n the backoff group is
	// derived from (AM33); 0 = unset (group 1).
	committeeSize int

	// fixedBase disables the adaptive base (profile 1): the first-view
	// timeout is the configured base and latency samples are dropped.
	fixedBase bool

	// rearm is signalled whenever the deadline is reset (AM42), so a loop
	// waiting on TimeoutChan re-reads it: an EARLIER deadline -- the base
	// timeout after a long back-off -- takes effect at once instead of
	// after the old timer fires.
	rearm chan struct{}
}

// RearmChan returns the channel signalled when the deadline is reset.
func (p *Pacemaker) RearmChan() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rearm == nil {
		p.rearm = make(chan struct{}, 1)
	}
	return p.rearm
}

// BackoffGroupSize is AM33's group g = min(f+1, 3), f = floor((n-1)/3): the
// timeout doubles once per g consecutive timeouts. n <= 0 gives 1.
func BackoffGroupSize(n int) uint32 {
	if n <= 0 {
		return 1
	}
	return uint32(min((n-1)/3+1, 3))
}

// SetCommitteeSize sets the committee size n the backoff group uses.
func (p *Pacemaker) SetCommitteeSize(n int) {
	p.mu.Lock()
	p.committeeSize = n
	p.mu.Unlock()
}

const (
	latencyWindow      = 20  // Number of recent latency samples to keep
	maxBackoffExponent = 63  // Prevent overflow in 2^n calculation
)

// NewPacemaker creates a new pacemaker with the given base and maximum timeout durations.
func NewPacemaker(baseTimeoutMs, maxTimeoutMs uint64) *Pacemaker {
	base := time.Duration(baseTimeoutMs) * time.Millisecond
	max := time.Duration(maxTimeoutMs) * time.Millisecond
	return &Pacemaker{
		baseTimeout:     base,
		maxTimeout:      max,
		deadline:        time.Now().Add(base),
		recentLatencies: make([]time.Duration, 0, latencyWindow),
	}
}

// SetFixedBase turns the adaptive base off (on=true) or back on. Profile 1
// sets it: the observed commit latency includes the slot-align wait
// (blockIntervalMs), so 2*p95 would lift the base above the configured
// one, and the genesis digest commits to the timeouts, so every member must
// use the same values or members diverge: the effective timer derived from
// the genesis (params.Profile1EffectiveTimeoutsMs), never an observed one.
// Turning it on also drops the samples already collected.
func (p *Pacemaker) SetFixedBase(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fixedBase = on
	if on {
		p.recentLatencies = p.recentLatencies[:0]
		p.latencyCursor = 0
	}
}

// ObserveCommitLatency records an observed commit latency for adaptive timeout
// calculation. It is a no-op while the base is fixed (SetFixedBase).
func (p *Pacemaker) ObserveCommitLatency(latency time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fixedBase {
		return
	}

	if len(p.recentLatencies) < latencyWindow {
		p.recentLatencies = append(p.recentLatencies, latency)
	} else {
		p.recentLatencies[p.latencyCursor%latencyWindow] = latency
	}
	p.latencyCursor++
}

// effectiveBaseTimeout returns the adaptive base timeout considering observed latencies.
// Caller must hold at least p.mu.RLock.
func (p *Pacemaker) effectiveBaseTimeout() time.Duration {
	if p.fixedBase || len(p.recentLatencies) < 5 {
		return p.baseTimeout
	}

	// Compute p95 of recent latencies. Copy the slice to avoid sorting the original.
	sorted := make([]int64, len(p.recentLatencies))
	for i, d := range p.recentLatencies {
		sorted[i] = d.Milliseconds()
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	p95Idx := len(sorted) * 95 / 100
	if p95Idx >= len(sorted) {
		p95Idx = len(sorted) - 1
	}
	p95Ms := sorted[p95Idx]

	// Effective base = max(configured, 2 × p95), capped at max_timeout.
	adaptiveMs := p95Ms * 2
	effectiveMs := p.baseTimeout.Milliseconds()
	if adaptiveMs > effectiveMs {
		effectiveMs = adaptiveMs
	}
	maxMs := p.maxTimeout.Milliseconds()
	if effectiveMs > maxMs {
		effectiveMs = maxMs
	}
	return time.Duration(effectiveMs) * time.Millisecond
}

// TimeoutDuration returns the timeout duration for the given number of consecutive timeouts.
// Uses exponential backoff (AM33): effective_base * 2^floor(consecutive_timeouts / g),
// capped at max_timeout, g = BackoffGroupSize(committee size).
func (p *Pacemaker) TimeoutDuration(consecutiveTimeouts uint32) time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()

	base := p.effectiveBaseTimeout()
	exp := consecutiveTimeouts / BackoffGroupSize(p.committeeSize)
	if exp > maxBackoffExponent {
		exp = maxBackoffExponent
	}
	multiplier := uint64(1) << exp
	timeoutMs := uint64(base.Milliseconds()) * multiplier
	maxMs := uint64(p.maxTimeout.Milliseconds())
	if timeoutMs > maxMs || timeoutMs < uint64(base.Milliseconds()) { // overflow check
		timeoutMs = maxMs
	}
	return time.Duration(timeoutMs) * time.Millisecond
}

// ResetForView resets the timer for a new view with the appropriate backoff duration.
func (p *Pacemaker) ResetForView(view ViewNumber, consecutiveTimeouts uint32) {
	p.setDeadline(time.Now().Add(p.TimeoutDuration(consecutiveTimeouts)))
}

// BaseTimeout returns the effective base timeout base_eff (the fixed
// genesis base on profile 1).
func (p *Pacemaker) BaseTimeout() time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.effectiveBaseTimeout()
}

// anchoredArm is the outcome of an AM46a arm, for the debug log.
type anchoredArm struct {
	timeoutMs, marginMs, deadlineMs uint64
	term                            string
}

// ResetForViewAnchored arms the AM46a deadline of a view entered at entry
// whose AM46 anchor is anchorMs (unix ms, entry <= anchor <= entry + I):
//
//	deadline = max(entry + T, anchor + m(c)),  T = timeout(c),
//	m(c)     = min(T, ceil(T * I / (2 * base_eff)))
//
// (params.Profile1AM46aDeadlineMs). The view-entry arm passes the entered
// view's c, the restart arm c = 0 (max(now + base_eff, anchor + m(0))).
// entry is taken in whole milliseconds, as the rule is: the deadline lands
// on the millisecond grid and keeps entry's monotonic clock reading, so a
// wall-clock step after entry does not move it. A deadline too far out to
// be a time.Duration from entry (never on a validated genesis) falls back
// to entry + T. The rearm signal is sent as for ResetForView.
func (p *Pacemaker) ResetForViewAnchored(view ViewNumber, consecutiveTimeouts uint32, entry time.Time, anchorMs, intervalMs uint64) anchoredArm {
	timeout := p.TimeoutDuration(consecutiveTimeouts)
	tMs := uint64(timeout.Milliseconds())
	baseMs := uint64(p.BaseTimeout().Milliseconds())
	entryMs := entry.UnixMilli()
	arm := anchoredArm{timeoutMs: tMs}
	if entryMs < 0 || anchorMs < uint64(entryMs) {
		p.setDeadline(entry.Add(timeout))
		arm.deadlineMs, arm.term = uint64(entryMs)+tMs, params.Profile1TermEntryTimeout
		return arm
	}
	arm.deadlineMs, arm.marginMs, arm.term = params.Profile1AM46aDeadlineMs(uint64(entryMs), anchorMs, tMs, intervalMs, baseMs)
	offsetMs := arm.deadlineMs - uint64(entryMs) // >= T, no wrap: deadline >= entry + T
	if offsetMs > math.MaxInt64/uint64(time.Millisecond) {
		p.setDeadline(entry.Add(timeout))
		arm.deadlineMs, arm.term = uint64(entryMs)+tMs, params.Profile1TermEntryTimeout
		return arm
	}
	// Drop the entry's sub-millisecond part: the deadline is the rule's
	// integer millisecond.
	subMs := time.Duration(entry.UnixNano() - entryMs*int64(time.Millisecond))
	p.setDeadline(entry.Add(time.Duration(offsetMs)*time.Millisecond - subMs))
	return arm
}

// setDeadline stores deadline and signals the rearm channel.
func (p *Pacemaker) setDeadline(deadline time.Time) {
	p.mu.Lock()
	p.deadline = deadline
	if p.rearm == nil {
		p.rearm = make(chan struct{}, 1)
	}
	select {
	case p.rearm <- struct{}{}:
	default:
	}
	p.mu.Unlock()
}

// IsTimedOut returns true if the current view has timed out.
func (p *Pacemaker) IsTimedOut() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return time.Now().After(p.deadline) || time.Now().Equal(p.deadline)
}

// Remaining returns the remaining time until timeout.
func (p *Pacemaker) Remaining() time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	remaining := time.Until(p.deadline)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// Deadline returns the current deadline.
func (p *Pacemaker) Deadline() time.Time {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.deadline
}

// ExtendDeadline extends the current deadline by the given duration.
func (p *Pacemaker) ExtendDeadline(extra time.Duration) {
	p.mu.Lock()
	p.deadline = p.deadline.Add(extra)
	p.mu.Unlock()
}

// Stop permanently disables the pacemaker (no more timeouts).
func (p *Pacemaker) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	if p.timer != nil {
		p.timer.Stop()
	}
}

// TimeoutChan returns a channel that fires when the current view times out.
// The timer is reused across calls to prevent goroutine/memory leaks.
func (p *Pacemaker) TimeoutChan() <-chan time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return nil // nil channel blocks forever
	}

	remaining := time.Until(p.deadline)
	if remaining <= 0 {
		remaining = time.Millisecond // fire immediately
	}
	if p.timer == nil {
		p.timer = time.NewTimer(remaining)
	} else {
		if !p.timer.Stop() {
			select {
			case <-p.timer.C:
			default:
			}
		}
		p.timer.Reset(remaining)
	}
	return p.timer.C
}

// StopTimer cleans up the reusable timer. Call during shutdown.
func (p *Pacemaker) StopTimer() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.timer != nil {
		p.timer.Stop()
	}
}

// WatchContext starts a goroutine that stops the timer when ctx is cancelled.
// Prevents timer leak on node shutdown. Only the first call takes effect.
func (p *Pacemaker) WatchContext(ctx context.Context) {
	p.mu.Lock()
	if p.watchStarted || p.stopped {
		p.mu.Unlock()
		return
	}
	p.watchStarted = true
	p.mu.Unlock()
	go func() {
		<-ctx.Done()
		p.StopTimer()
	}()
}

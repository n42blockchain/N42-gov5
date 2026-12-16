// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// T1: one member loses the OutputBlockCommitted of one block (the engine's
// emit() drops it when outputCh is full, engine.go emit), while later
// commits flow normally. Does the member's applied and canonical head pass
// that block, how long after the drop, and which path does it?
//
// Harness: zz_liveness_harness_test.go (real engines and a real Service for
// the member; the member's chain and sync are a model, see there).

package hotstuff

import (
	"strings"
	"testing"
	"time"
)

const (
	ltGap      = 250 * time.Millisecond // one view per 250 ms
	ltHoleNum  = 5                      // the block whose commit output is lost
	ltMemberIx = 3                      // M: follower in most views, leader of views 3, 7, ...
)

func (n *ltNet) dropFirstCommitOf(num uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	done := false
	n.dropCommit = func(o EngineOutput) bool {
		if done {
			return false
		}
		if got, ok := n.net.number(o.Hash); ok && got == num {
			done = true
			return true
		}
		return false
	}
}

func (n *ltNet) dropTime(t *testing.T) time.Time {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.droppedAt) != 1 {
		t.Fatalf("dropped %d commit outputs, want exactly 1", len(n.droppedAt))
	}
	return n.droppedAt[0]
}

func (n *ltNet) logTimeline(t *testing.T, t0 time.Time) {
	t.Helper()
	n.chain.mu.Lock()
	evs := append([]ltEvent(nil), n.chain.events...)
	n.chain.mu.Unlock()
	shown := 0
	for _, e := range evs {
		if e.kind == "applied" || (e.kind == "canon" && shown > 40) {
			continue
		}
		t.Logf("  +%7.3fs %-24s %s", e.at.Sub(t0).Seconds(), e.kind, e.detail)
		shown++
	}
}

// TestLivenessT1DroppedCommitOutputBodyPresent: M holds and applied block 5
// (it voted on it), only the commit output is lost. Expected and measured:
// the next commit's CommitToCanonical walk canonicalizes block 5 together
// with block 6, one view later. No sync path is needed.
func TestLivenessT1DroppedCommitOutputBodyPresent(t *testing.T) {
	ltSkipShort(t)
	n := newLTNet(t, 4, ltMemberIx)
	n.dropFirstCommitOf(ltHoleNum)
	t0 := time.Now()
	n.run(30*time.Second, ltGap, nil)

	drop := n.dropTime(t)
	canon, applied := n.chain.heads()
	hole := n.net.byNum[ltHoleNum]
	appliedAt, ok := n.chain.appliedTime(hole.hash)
	if !ok {
		t.Fatalf("block %d never applied on M", ltHoleNum)
	}
	canonAt, ok := n.chain.canonicalReachedAt(ltHoleNum)
	if !ok {
		n.logTimeline(t, t0)
		t.Fatalf("STALL: M's canonical head never passed block %d (canonical %d, applied %d, network %d)", ltHoleNum, canon, applied, n.honestHeight())
	}
	// The canonical move that covered the hole: from below it to above it.
	jumped := false
	for _, e := range n.chain.eventsOf("canon") {
		if strings.HasPrefix(e.detail, "from=4 ") && !strings.HasSuffix(e.detail, " to=5") {
			jumped = true
		}
	}
	t.Logf("T1 body-present: drop at +%.3fs; block %d applied at +%.3fs (before the drop: %v); canonical passed it at +%.3fs = %v after the drop; path: %s",
		drop.Sub(t0).Seconds(), ltHoleNum, appliedAt.Sub(t0).Seconds(), appliedAt.Before(drop),
		canonAt.Sub(t0).Seconds(), canonAt.Sub(drop).Round(time.Millisecond),
		map[bool]string{true: "next commit's CommitToCanonical walk (canonical 4 -> 6+ in one commit)", false: "other (see timeline)"}[jumped])
	t.Logf("end: M canonical %d applied %d, network committed %d; catch-up requests: CatchUpTo %d, early returns %d, tick %d",
		canon, applied, n.honestHeight(), len(n.chain.eventsOf("catchupto")), len(n.chain.eventsOf("catchupto-early-return")), len(n.chain.eventsOf("tick")))
	if !jumped {
		n.logTimeline(t, t0)
		t.Fatal("block 5 was not canonicalized by the next commit's walk")
	}
	if d := canonAt.Sub(drop); d > 2*ltGap+time.Second {
		t.Fatalf("recovery took %v, want about one view", d)
	}
	if lag := n.honestHeight() - canon; lag > 3 {
		t.Fatalf("M ends %d blocks behind the network", lag)
	}
	if signed := n.memberSignedSince(drop); len(signed) == 0 {
		t.Fatal("M stopped voting after the drop")
	}
}

// TestLivenessT1DroppedCommitMissingBodyServed: M never received block 5's
// push AND loses its commit output; peers serve the block. M must fetch it.
func TestLivenessT1DroppedCommitMissingBodyServed(t *testing.T) {
	ltSkipShort(t)
	n := newLTNet(t, 4, ltMemberIx)
	n.dropFirstCommitOf(ltHoleNum)
	n.withholdPush = func(b *ltBlock) bool { return b.number == ltHoleNum }
	t0 := time.Now()
	n.run(30*time.Second, ltGap, nil)

	drop := n.dropTime(t)
	canon, applied := n.chain.heads()
	hole := n.net.byNum[ltHoleNum]
	appliedAt, ok := n.chain.appliedTime(hole.hash)
	canonAt, ok2 := n.chain.canonicalReachedAt(ltHoleNum)
	if !ok || !ok2 {
		n.logTimeline(t, t0)
		t.Fatalf("STALL: block %d applied=%v canonical=%v on M (canonical %d, applied %d, network %d)", ltHoleNum, ok, ok2, canon, applied, n.honestHeight())
	}
	path := n.chain.arrivalPath(hole.hash)
	t.Logf("T1 missing-body served: drop at +%.3fs; block %d body arrived by %q, applied at +%.3fs (%v relative to the drop); canonical passed it at +%.3fs (%v after the drop)",
		drop.Sub(t0).Seconds(), ltHoleNum, path, appliedAt.Sub(t0).Seconds(), appliedAt.Sub(drop).Round(time.Millisecond),
		canonAt.Sub(t0).Seconds(), canonAt.Sub(drop).Round(time.Millisecond))
	t.Logf("end: M canonical %d applied %d, network committed %d; CatchUpTo %d, early returns %d, tick %d",
		canon, applied, n.honestHeight(), len(n.chain.eventsOf("catchupto")), len(n.chain.eventsOf("catchupto-early-return")), len(n.chain.eventsOf("tick")))
	if path == "push" || path == "" {
		t.Fatalf("block %d arrived by %q; the withheld push leaked", ltHoleNum, path)
	}
	if d := canonAt.Sub(drop); d > 3*time.Second {
		t.Fatalf("recovery took %v", d)
	}
	if lag := n.honestHeight() - canon; lag > 3 {
		t.Fatalf("M ends %d blocks behind the network", lag)
	}
}

// TestLivenessT1DroppedCommitMissingBodyUnavailable: as above, but no peer
// serves block 5 to M for 20 s (2.5 catch-up ticks) after the drop. While
// it is unavailable M cannot apply 6, 7, ... (unknown ancestor) and cannot
// vote. Measured: whether M recovers once the block is served again, how
// long after, by which path, and whether any CatchUpTo returned early
// while the hole was open.
func TestLivenessT1DroppedCommitMissingBodyUnavailable(t *testing.T) {
	ltSkipShort(t)
	n := newLTNet(t, 4, ltMemberIx)
	n.dropFirstCommitOf(ltHoleNum)
	n.withholdPush = func(b *ltBlock) bool { return b.number == ltHoleNum }
	var release time.Time
	var released bool
	n.net.mu.Lock()
	n.net.unserved = func(b *ltBlock) bool { return b.number == ltHoleNum && !released }
	n.net.mu.Unlock()
	t0 := time.Now()
	n.run(50*time.Second, ltGap, func(b *ltBlock) {
		n.mu.Lock()
		dropped := len(n.droppedAt) == 1
		var at time.Time
		if dropped {
			at = n.droppedAt[0]
		}
		n.mu.Unlock()
		if dropped && !released && time.Since(at) >= 20*time.Second {
			n.net.mu.Lock()
			released, release = true, time.Now()
			n.net.mu.Unlock()
		}
	})

	drop := n.dropTime(t)
	if !released {
		t.Fatal("block 5 was never released")
	}
	canon, applied := n.chain.heads()
	hole := n.net.byNum[ltHoleNum]
	// Behaviour while unavailable.
	signedDuring, commitVotesDuring := 0, 0
	var lastVoteView ViewNumber
	for _, s := range n.memberSignedSince(drop) {
		if s.at.Before(release) {
			if s.kind == MsgVote {
				signedDuring++
				lastVoteView = s.view
			} else {
				commitVotesDuring++
			}
		}
	}
	earlyDuring := 0
	for _, e := range n.chain.eventsOf("catchupto-early-return") {
		if e.at.After(drop) && e.at.Before(release) {
			earlyDuring++
		}
	}
	misses := len(n.chain.eventsOf("fetch-miss"))
	gaps := len(n.chain.eventsOf("range-gap"))
	appliedAt, ok := n.chain.appliedTime(hole.hash)
	canonAt, ok2 := n.chain.canonicalReachedAt(ltHoleNum)
	t.Logf("T1 missing-body unavailable 20 s: drop at +%.3fs, release at +%.3fs; during the outage M signed %d Round-1 votes (last in view %d) and %d commit votes, %d by-hash misses, %d range gaps, %d CatchUpTo early returns, ticks so far %d",
		drop.Sub(t0).Seconds(), release.Sub(t0).Seconds(), signedDuring, lastVoteView, commitVotesDuring, misses, gaps, earlyDuring, len(n.chain.eventsOf("tick")))
	if !ok || !ok2 {
		n.logTimeline(t, t0)
		t.Fatalf("STALL: after the release block %d applied=%v canonical=%v on M (canonical %d, applied %d, network %d)", ltHoleNum, ok, ok2, canon, applied, n.honestHeight())
	}
	path := n.chain.arrivalPath(hole.hash)
	firstVote := time.Duration(-1)
	for _, s := range n.memberSignedSince(release) {
		if s.kind == MsgVote {
			firstVote = s.at.Sub(release)
			break
		}
	}
	t.Logf("recovery: block %d arrived by %q, applied %v after the release (%v after the drop); canonical passed it %v after the release; M's first Round-1 vote %v after the release; end: M canonical %d applied %d, network %d",
		ltHoleNum, path, appliedAt.Sub(release).Round(time.Millisecond), appliedAt.Sub(drop).Round(time.Millisecond),
		canonAt.Sub(release).Round(time.Millisecond), firstVote.Round(time.Millisecond), canon, applied, n.honestHeight())
	n.logTimeline(t, t0)
	if appliedAt.Before(release) {
		t.Fatalf("block %d applied before it was served", ltHoleNum)
	}
	if d := canonAt.Sub(release); d > ltTickInterval+2*time.Second {
		t.Fatalf("recovery after release took %v, more than one tick", d)
	}
	if lag := n.honestHeight() - canon; lag > 3 {
		t.Fatalf("M ends %d blocks behind the network", lag)
	}
}

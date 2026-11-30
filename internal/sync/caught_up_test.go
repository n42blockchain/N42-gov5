// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

type caughtUpChain struct {
	*p1TestChain
	head    block.IBlock
	retries int
}

func (c *caughtUpChain) CurrentBlock() block.IBlock { return c.head }
func (c *caughtUpChain) RetryFutureBlocks()         { c.retries++ }

type caughtUpNotifier struct {
	recordingNotifier
	caughtUp int
}

func (n *caughtUpNotifier) NotifyCaughtUp() {
	n.mu.Lock()
	n.caughtUp++
	n.mu.Unlock()
}

func (n *caughtUpNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.caughtUp
}

func newCaughtUpService(headNumber uint64) (*Service, *caughtUpChain, *caughtUpNotifier) {
	n := &caughtUpNotifier{}
	chain := &caughtUpChain{
		p1TestChain: &p1TestChain{deferredTestChain: &deferredTestChain{results: []deferredResult{{checked: true}}}, cfg: p1Config},
		head:        testBlock(headNumber, types.Hash{0x01}),
	}
	return &Service{cfg: &config{chain: chain, blockImportNotifier: n}}, chain, n
}

// AM42: at the head (gap <= 2) consensus is told once per call, after the
// future queue ran; further behind it is not told.
func TestNotifyCaughtUpOnlyAtHead(t *testing.T) {
	svc, chain, n := newCaughtUpService(100)
	svc.verifiedCommitTarget.Store(102)
	svc.notifyCaughtUp("test")
	if n.count() != 1 || chain.retries != 1 {
		t.Fatalf("at head: caughtUp=%d retries=%d, want 1 and 1", n.count(), chain.retries)
	}
	svc.verifiedCommitTarget.Store(110)
	svc.notifyCaughtUp("test")
	if n.count() != 1 {
		t.Fatalf("notified with a gap of 10 (%d)", n.count())
	}
	// A notifier without the method is simply skipped.
	svc.cfg.blockImportNotifier = &recordingNotifier{}
	svc.verifiedCommitTarget.Store(100)
	svc.notifyCaughtUp("test")
}

// AM42: a block the future queue inserts gets the import notice and the
// profile-1 proposal check, as a direct import does.
func TestFutureInsertedBlockIsNotifiedAndChecked(t *testing.T) {
	svc, chain, n := newCaughtUpService(100)
	blk := testBlock(101, types.Hash{0xB1})
	// A child that arrived first and waits on this block for its check.
	child := testBlock(102, blk.Hash())
	svc.deferredMu.Lock()
	if svc.deferredPending == nil {
		svc.deferredPending = map[types.Hash][]block.IBlock{}
	}
	svc.deferredPending[blk.Hash()] = append(svc.deferredPending[blk.Hash()], child)
	svc.deferredMu.Unlock()

	svc.onFutureInserted(blk)
	if n.imported != 1 || chain.callCount() != 2 || n.checkedCount() != 2 {
		t.Fatalf("imported=%d checks=%d notifiedChecked=%d, want 1/2/2 (block + its deferred child)",
			n.imported, chain.callCount(), n.checkedCount())
	}
}

// AM42: one catch-up worker exit notifies once, however many targets the
// worker drained (a target enqueued while it ran is coalesced); the next
// exit notifies again; a worker that never ran a pass does not notify.
func TestCatchUpExitNotifiesOncePerExit(t *testing.T) {
	svc, chain, n := newCaughtUpService(100)
	svc.verifiedCommitTarget.Store(120)
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	passes := 0
	svc.catchUpRunner = func(target uint64) bool {
		passes++
		started <- struct{}{}
		<-release
		chain.head = testBlock(target, types.Hash{0x01})
		return true
	}
	done := make(chan struct{})
	go func() { svc.enqueueCatchUpNow(115); close(done) }()
	<-started
	svc.enqueueCatchUpNow(120) // coalesced into the running worker
	release <- struct{}{}
	<-started
	release <- struct{}{}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("catch-up worker did not exit")
	}
	if passes != 2 || n.count() != 1 {
		t.Fatalf("passes=%d notices=%d, want 2 passes and 1 notice", passes, n.count())
	}
	close(release)
	svc.verifiedCommitTarget.Store(130)
	svc.enqueueCatchUpNow(130)
	if n.count() != 2 {
		t.Fatalf("second exit: %d notices, want 2", n.count())
	}
	svc.catchUpRunner = func(uint64) bool { return false }
	svc.enqueueCatchUpNow(140)
	if n.count() != 2 {
		t.Fatal("a worker that ran no pass notified")
	}
}

// AM42, stk1 B1: the worker exit notifies exactly when a pass was a real
// catch-up mode entry, by the entry rule itself (farBehind: target more than
// the Range entry gap above the head, or S5 Range mode). A worker that only
// pulled the block a just-arrived CommitQC certified (head+1, "committed
// block not executed locally") -- or any gap within the live window -- ran
// while the node was live. Its exit is not a catch-up exit and must not make
// consensus announce the view with a Timeout. Neither does a worker that
// entered but imported nothing.
func TestCatchUpExitMirrorsEntry(t *testing.T) {
	svc, chain, n := newCaughtUpService(110)
	gap := svc.syncModes.enterGap()
	pull := func(target uint64) bool {
		chain.head = testBlock(target, types.Hash{0x01})
		return true
	}
	svc.catchUpRunner = pull
	for _, lag := range []uint64{1, 2, gap} { // within the live window
		target := currentBlockNumberOrZero(chain) + lag
		svc.verifiedCommitTarget.Store(target)
		svc.enqueueCatchUpNow(target)
	}
	if n.count() != 0 {
		t.Fatalf("a live-window fetch notified consensus %d times", n.count())
	}

	target := currentBlockNumberOrZero(chain) + gap + 1 // the entry gap
	svc.verifiedCommitTarget.Store(target)
	svc.catchUpRunner = func(uint64) bool { return true } // ran, imported nothing
	svc.enqueueCatchUpNow(target)
	if n.count() != 0 {
		t.Fatal("a worker that imported nothing notified")
	}

	// Control: entered (gap > enterGap) and pulled up to the head.
	svc.catchUpRunner = pull
	svc.enqueueCatchUpNow(target)
	if n.count() != 1 {
		t.Fatalf("a real catch-up exit notified %d times, want 1", n.count())
	}

	// S5 Range mode is a catch-up entry whatever the pass's own gap.
	defer setPipelineForTest(true)()
	m := &svc.syncModes
	m.mu.Lock()
	m.enterLocked(syncModeRange, time.Now())
	m.mu.Unlock()
	target = currentBlockNumberOrZero(chain) + 1
	svc.verifiedCommitTarget.Store(target)
	svc.enqueueCatchUpNow(target)
	if n.count() != 2 {
		t.Fatalf("a Range-mode pass exit notified %d times, want 2", n.count()-1)
	}
}

// AM42: the Range -> Live transition notifies once; staying Live does not.
func TestRangeToLiveNotifiesOnce(t *testing.T) {
	defer setPipelineForTest(true)()
	svc, _, n := newCaughtUpService(100)
	svc.verifiedCommitTarget.Store(101)
	m := &svc.syncModes
	m.mu.Lock()
	m.initLocked()
	m.p.minRangeDwell, m.p.exitDwell = 0, 0
	m.enterLocked(syncModeRange, time.Now().Add(-time.Second))
	m.mu.Unlock()

	if mode := svc.observeSyncMode(true); mode != syncModeLive {
		t.Fatalf("mode %v, want Live", mode)
	}
	deadline := time.Now().Add(5 * time.Second)
	for n.count() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	svc.observeSyncMode(true)
	svc.observeSyncMode(false)
	time.Sleep(50 * time.Millisecond)
	if got := n.count(); got != 1 {
		t.Fatalf("Range -> Live notices = %d, want 1", got)
	}
}

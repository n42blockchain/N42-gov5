// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// Regression guard: a node restarted after a long stop must replay its
// journalled locked block without consulting the local clock or the current
// view. The only wall-clock bound in profile 1 (B4, StaticHeaderCheck) is an
// upper bound applied at vote time; recovery and header import ignore it.
func TestReplayAfterLongStopIgnoresWallClock(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)

	// First run: lock a block at view 4 and journal it through the service.
	_, pre, preOut := e7aService(t, setup, base)
	lock := *buildPaperTestQC(t, setup, 4, types.Hash{0xA4})
	pre.RestoreState(5, lock, GenesisQC(), 0)
	if err := base.JournalVote(pre.SnapshotState()); err != nil {
		t.Fatalf("JournalVote: %v", err)
	}
	drainOutputs(preOut)
	// Stop: nothing else runs.

	// Restart ten years later: the injectable clock is far past every
	// timestamp the journalled block carries.
	post, e, _ := e7aService(t, setup, base)
	future := time.Now().AddDate(10, 0, 0)
	post.engine.now = func() time.Time { return future }
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("recovery panicked: %v", r)
		}
	}()
	if err := post.recoverState(); err != nil {
		t.Fatalf("recoverState after a long stop: %v", err)
	}
	if got := e.LockedQC(); got.View != 4 || got.BlockHash != lock.BlockHash {
		t.Fatalf("restored lock = view %d %x, want view 4 %x", got.View, got.BlockHash, lock.BlockHash)
	}
}

// A historical header re-imported after a long stop passes VerifyHeader and
// the vote-time bound (an upper bound only).
func TestReplayHistoricalHeaderIgnoresWallClock(t *testing.T) {
	f := newP1Fixture(t)
	hs := f.chainOf(2)
	h := f.seal(f.child(hs[2], 3, nil))
	f.hs.now = func() time.Time { return time.Unix(int64(h.Time), 0).AddDate(10, 0, 0) }
	if err := f.hs.VerifyHeader(f.chain, h, true); err != nil {
		t.Fatalf("VerifyHeader of a decade-old header: %v", err)
	}
	if err := f.hs.StaticHeaderCheck(f.chain, h, f.hs.now()); err != nil {
		t.Fatalf("StaticHeaderCheck of a decade-old header: %v", err)
	}
}

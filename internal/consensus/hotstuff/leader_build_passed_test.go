// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// commitRows writes the canonical rows and the marker of a commit.
func commitRows(t *testing.T, f *parentAppliedFixture, from uint64, chain ...types.Hash) {
	t.Helper()
	if err := f.svc.db.Update(context.Background(), func(tx kv.RwTx) error {
		for i, h := range chain {
			if err := rawdb.WriteCanonicalHash(tx, h, from+uint64(i)); err != nil {
				return err
			}
		}
		return rawdb.WriteHotStuffCommittedHead(tx, chain[len(chain)-1])
	}); err != nil {
		t.Fatal(err)
	}
}

// A lost build is not run again once a block committed since its first trigger
// passed its parent. In a later view a parent beside the committed chain goes to
// the miner, which reports the fork.
func TestLostBuildEndsWhenACommitPassesItsParent(t *testing.T) {
	const at = 14527898
	for _, c := range []struct {
		name             string
		commit           func(f *parentAppliedFixture)
		again, laterView bool
	}{
		{"on the parent", func(f *parentAppliedFixture) {
			child := &block.Header{ParentHash: f.locked, Number: uint256.NewInt(at + 1), Difficulty: uint256.NewInt(0)}
			if err := f.svc.db.Update(context.Background(), func(tx kv.RwTx) error { rawdb.WriteHeader(tx, child); return nil }); err != nil {
				t.Fatal(err)
			}
			commitRows(t, f, at-1, f.committed, f.locked, child.Hash())
		}, false, false},
		{"beside the parent", func(f *parentAppliedFixture) { commitRows(t, f, at-1, f.committed, f.sibling) }, false, true},
		{"the parent itself", func(f *parentAppliedFixture) { commitRows(t, f, at-1, f.committed, f.locked) }, true, true},
		{"nothing", func(*parentAppliedFixture) {}, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			begin := func() (*parentAppliedFixture, *hookedRetryProducer) {
				f, _, p := newLeaderBuildRetryFixture(t)
				commitRows(t, f, at-1, f.committed)
				f.svc.triggerBlockProduction(4, f.locked)
				expectBuild(t, p, f.locked, "first trigger")
				c.commit(f)
				return f, p
			}
			later, laterProducer := begin() // before the hook of the other one runs
			f, p := begin()
			for range 2 {
				p.hook(f.locked, lostBuildErr())
				if c.again {
					expectBuild(t, p, f.locked, "rebuild")
				} else {
					expectNoBuild(t, p, "after the commit")
				}
			}
			later.svc.triggerBlockProduction(8, later.locked)
			if c.laterView {
				expectBuild(t, laterProducer, later.locked, "a later view")
			} else {
				expectNoBuild(t, laterProducer, "in a later view")
			}
		})
	}
}

// A request that waits, because the leader is behind or its parent is not applied,
// keeps the committed head of its first trigger. It ends when a commit passes its
// parent meanwhile.
func TestWaitingBuildEndsWhenACommitPassesItsParent(t *testing.T) {
	const at = 14527898
	for _, behind := range []bool{false, true} {
		for _, passed := range []bool{false, true} {
			f, _, fetcher, producer := newProductionRetryFixture(t)
			commitRows(t, f, at-1, f.committed)
			if behind {
				fetcher.behind.Store(blockProductionSyncGate + 1)
			}
			f.svc.triggerBlockProduction(4, f.locked)
			if !f.svc.pendingProduction.is(4, f.locked) || len(producer.parents) != 0 {
				t.Fatalf("behind %v: the build does not wait", behind)
			}
			if passed {
				commitRows(t, f, at-1, f.committed, f.sibling)
			}
			fetcher.behind.Store(0)
			fetcher.applied.Store(true)
			f.setApplied(t, at, f.locked)
			counted, want := metricLeaderBuildPassed.Get(), 1
			if passed {
				want = 0
			}
			f.svc.triggerBlockProduction(4, f.locked)
			if len(producer.parents) != want || f.svc.pendingProduction != nil {
				t.Errorf("behind %v, passed %v: %d builds, want %d, request waiting %v", behind, passed,
					len(producer.parents), want, f.svc.pendingProduction != nil)
			}
			if got := metricLeaderBuildPassed.Get() - counted; got != uint64(1-want) {
				t.Errorf("behind %v, passed %v: %d passed builds counted", behind, passed, got)
			}
			if passed { // the base stays for the rest of the view
				f.svc.triggerBlockProduction(4, f.locked)
				if len(producer.parents) != 0 {
					t.Errorf("behind %v: a build after the passed one", behind)
				}
			}
		}
	}
}

type catchUpCounter struct {
	retryTestFetcher
	catchUps atomic.Int32
}

func (f *catchUpCounter) CatchUp() { f.catchUps.Add(1) }

// A leader that is behind asks for catch-up and gives its view up, also when a
// commit passed its parent.
func TestBehindLeaderCatchesUpWhenItsParentIsPassed(t *testing.T) {
	const at = 14527898
	for _, passed := range []bool{false, true} {
		f, e, _, producer := newProductionRetryFixture(t)
		fetcher := new(catchUpCounter)
		fetcher.applied.Store(true)
		fetcher.behind.Store(blockProductionSyncGate + 1)
		f.svc.SetBlockFetcher(fetcher)
		commitRows(t, f, at-1, f.committed)
		if passed {
			child := &block.Header{ParentHash: f.locked, Number: uint256.NewInt(at + 1), Difficulty: uint256.NewInt(0)}
			if err := f.svc.db.Update(context.Background(), func(tx kv.RwTx) error { rawdb.WriteHeader(tx, child); return nil }); err != nil {
				t.Fatal(err)
			}
			commitRows(t, f, at-1, f.committed, f.locked, child.Hash())
		}
		f.svc.triggerBlockProduction(4, f.locked)
		timedOut := func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.roundState.TimedOutInView(4)
		}
		for deadline := time.Now().Add(5 * time.Second); fetcher.catchUps.Load() == 0 || !timedOut(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("passed %v: %d catch-ups, timed out %v", passed, fetcher.catchUps.Load(), timedOut())
			}
		}
		if !f.svc.pendingProduction.is(4, f.locked) || len(producer.parents) != 0 {
			t.Errorf("passed %v: the request does not wait", passed)
		}
	}
}

func TestLockViewOf(t *testing.T) {
	f, _, _, _ := newProductionRetryFixture(t)
	if got := f.svc.lockViewOf(f.locked); got != 3 {
		t.Errorf("view %d for the locked block, want 3", got)
	}
	if got := f.svc.lockViewOf(f.sibling); got != 0 {
		t.Errorf("view %d for another block, want 0", got)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// mxc3 J-rs view 70: the leader triggered its build on the highQC block, and
// 21 ms later a passive import applied a late child of that block (the
// silenced previous leader's view-69 block). The miner tree no longer held
// the parent's state, the build failed with "parent is not the applied head",
// and nothing built again: no proposal, the view timed out. The miner now
// reports such a lost build and the service re-runs the leader gate (which
// aligns the applied head back to the same parent) and builds again while
// the view still allows a proposal.

package hotstuff

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// hookedRetryProducer is a retryTestProducer that also exposes the miner's
// lost-build hook, as *miner.Miner does.
type hookedRetryProducer struct {
	retryTestProducer
	hook func(types.Hash, error)
}

func (p *hookedRetryProducer) SetLeaderBuildFailedHook(fn func(types.Hash, error)) { p.hook = fn }

func newLeaderBuildRetryFixture(t *testing.T) (*parentAppliedFixture, *ConsensusEngine, *hookedRetryProducer) {
	t.Helper()
	prev := leaderBuildRetryBackoff
	leaderBuildRetryBackoff = 5 * time.Millisecond
	t.Cleanup(func() { leaderBuildRetryBackoff = prev })

	f := newParentAppliedFixture(t)
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.roundState.AdvanceView(4) // validator 0 leads view 4
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 3, BlockHash: f.locked})
	fetcher := new(retryTestFetcher)
	fetcher.applied.Store(true)
	producer := &hookedRetryProducer{retryTestProducer: retryTestProducer{parents: make(chan types.Hash, 8)}}
	s := NewService(&HotStuff{engine: e}, nil, f.svc.db, "test", "test")
	s.SetBlockFetcher(fetcher)
	s.SetBlockProducer(producer)
	if producer.hook == nil {
		t.Fatal("SetBlockProducer did not register the lost-build hook")
	}
	f.svc = s
	f.setApplied(t, 14527898, f.locked) // the parent is the applied head at trigger time
	t.Cleanup(func() { s.cancel(); s.wg.Wait() })
	s.wg.Add(1)
	go s.processOutputs()
	return f, e, producer
}

// applyLateChild stores a child of the parent and makes it the applied head,
// as the passive import of the late previous-view block did.
func applyLateChild(t *testing.T, f *parentAppliedFixture, salt uint64) {
	t.Helper()
	child := &block.Header{ParentHash: f.locked, Number: uint256.NewInt(14527899), Difficulty: uint256.NewInt(salt)}
	if err := f.svc.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, child)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.setApplied(t, 14527899, child.Hash())
}

func lostBuildErr() error {
	return fmt.Errorf("miner: speculative root computer unavailable: %w",
		fmt.Errorf("miner tree reloaded at root %x, build parent root %x: %w", []byte{1}, []byte{2}, internal.ErrMinerParentNotApplied))
}

func expectBuild(t *testing.T, p *hookedRetryProducer, parent types.Hash, what string) {
	t.Helper()
	select {
	case got := <-p.parents:
		if got != parent {
			t.Fatalf("%s: built on %x, want the gate's parent %x", what, got[:4], parent[:4])
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: no build", what)
	}
}

func expectNoBuild(t *testing.T, p *hookedRetryProducer, what string) {
	t.Helper()
	select {
	case got := <-p.parents:
		t.Fatalf("%s: unexpected build on %x", what, got[:4])
	case <-time.After(100 * time.Millisecond):
	}
}

// The exact mxc3 interleaving: trigger, a child of the parent applied 21 ms
// later, the build fails; the leader builds again on the same parent in the
// same view.
func TestLeaderRebuildsAfterPassiveApplyOfChild(t *testing.T) {
	f, e, p := newLeaderBuildRetryFixture(t)
	f.svc.triggerBlockProduction(4, f.locked)
	expectBuild(t, p, f.locked, "first trigger")

	time.Sleep(21 * time.Millisecond)
	applyLateChild(t, f, 1)
	p.hook(f.locked, lostBuildErr())
	expectBuild(t, p, f.locked, "rebuild after the lost build")
	if v := e.roundState.CurrentView(); v != 4 {
		t.Fatalf("rebuild left view 4 (now %d)", v)
	}
}

// The race repeats: two lost builds in a row, each rebuilt on the same parent.
func TestLeaderRebuildsWhenTheRaceRepeats(t *testing.T) {
	f, _, p := newLeaderBuildRetryFixture(t)
	f.svc.triggerBlockProduction(4, f.locked)
	expectBuild(t, p, f.locked, "first trigger")
	for i := uint64(1); i <= 2; i++ {
		applyLateChild(t, f, i)
		p.hook(f.locked, lostBuildErr())
		expectBuild(t, p, f.locked, fmt.Sprintf("rebuild %d", i))
	}
	expectNoBuild(t, p, "after the second rebuild")
}

// A lost build is rebuilt only while the member still leads the view, has not
// proposed and may produce; and only for the parent the trigger used.
func TestLeaderRebuildRefusedWhenStale(t *testing.T) {
	for _, change := range []string{"view", "leader", "proposed", "removed", "other-parent"} {
		t.Run(change, func(t *testing.T) {
			f, e, p := newLeaderBuildRetryFixture(t)
			f.svc.triggerBlockProduction(4, f.locked)
			expectBuild(t, p, f.locked, "first trigger")
			parent := f.locked
			e.mu.Lock()
			switch change {
			case "view":
				e.roundState.AdvanceView(5)
			case "leader":
				e.myIndex = 1
			case "proposed":
				e.roundState.EnterVoting()
			case "removed":
				e.removed = true
			case "other-parent":
				parent = f.sibling
			}
			e.mu.Unlock()
			p.hook(parent, lostBuildErr())
			expectNoBuild(t, p, change)
		})
	}
}

// mxv131 view 430: a restarted member leads the first view after its restart
// before the miner worker runs. The miner keeps the trigger and, once the
// worker starts, reports it through the lost-build hook; the leader then
// builds on the same parent in the same view. Once the view has moved on,
// the replayed trigger builds nothing.
func TestRestartedLeaderBuildsFirstViewAfterWorkerStarts(t *testing.T) {
	notStarted := fmt.Errorf("miner worker not started when the leader build was triggered")
	t.Run("same-view", func(t *testing.T) {
		f, e, p := newLeaderBuildRetryFixture(t)
		f.svc.triggerBlockProduction(4, f.locked)
		<-p.parents // the trigger the not-yet-running worker dropped
		p.hook(f.locked, notStarted)
		expectBuild(t, p, f.locked, "build after the worker started")
		if v := e.roundState.CurrentView(); v != 4 {
			t.Fatalf("build left view 4 (now %d)", v)
		}
	})
	t.Run("view-moved", func(t *testing.T) {
		f, e, p := newLeaderBuildRetryFixture(t)
		f.svc.triggerBlockProduction(4, f.locked)
		<-p.parents
		e.mu.Lock()
		e.roundState.AdvanceView(5)
		e.mu.Unlock()
		p.hook(f.locked, notStarted)
		expectNoBuild(t, p, "replay after the view moved")
	})
}

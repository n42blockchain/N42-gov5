package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// lockMovedRig is the leader of view 4 whose lock is a sibling of f.locked, from view 2.
type lockMovedRig struct {
	t        *testing.T
	f        *parentAppliedFixture
	s        *Service
	e        *ConsensusEngine
	out      chan EngineOutput
	setup    *testSetup
	fetcher  *retryTestFetcher
	producer *retryTestProducer
}

func newLockMovedRig(t *testing.T) *lockMovedRig {
	r := &lockMovedRig{t: t, f: newParentAppliedFixture(t), setup: newTestSetup(t, 4), fetcher: new(retryTestFetcher)}
	r.e, r.out = newTestEngine(t, r.setup, 0)
	r.e.roundState.AdvanceView(4)
	r.e.roundState.UpdateLockedQC(&QuorumCertificate{View: 2, BlockHash: r.f.sibling})
	r.producer = &retryTestProducer{parents: make(chan types.Hash, 8)}
	r.s = NewService(&HotStuff{engine: r.e}, nil, r.f.svc.db, "test", "test")
	r.s.SetBlockFetcher(r.fetcher)
	r.s.SetBlockProducer(r.producer)
	r.f.svc = r.s
	r.f.setApplied(t, 14527897, r.f.committed)
	t.Cleanup(func() { r.s.cancel(); r.s.wg.Wait() })
	return r
}

// timeout delivers a Timeout of member from for view 4 with the QC of view 3 for h.
func (r *lockMovedRig) timeout(from int, h types.Hash) {
	r.t.Helper()
	r.timeoutQC(from, 3, h)
}

func (r *lockMovedRig) timeoutQC(from int, view ViewNumber, h types.Hash) {
	r.t.Helper()
	qc := p1QC(r.t, r.setup.keys, r.setup.vs, view, h, SigningMessage(view, h), 0, 1, 2)
	if err := am38Deliver(r.t, r.e, am38Timeout(r.setup, r.e, 4, from, qc)); err != nil {
		r.t.Fatal(err)
	}
}

// run handles the engine's outputs as the output loop does and counts the proposals.
func (r *lockMovedRig) run() (proposals int) {
	for _, o := range drainOutputs(r.out) {
		if o.Type == OutputBroadcast && o.Message.Type == MsgProposal {
			proposals++
			continue
		}
		if !r.s.haltDropsOutput(o) {
			r.s.handleOutput(o, time.Time{})
		}
	}
	return proposals
}

func (r *lockMovedRig) wantBuilds(what string, want ...types.Hash) {
	r.t.Helper()
	if len(r.producer.parents) != len(want) {
		r.t.Fatalf("%s: %d builds, want %d", what, len(r.producer.parents), len(want))
	}
	for i, h := range want {
		if got := <-r.producer.parents; got != h {
			r.t.Fatalf("%s: build %d on %s, want %s", what, i, got, h)
		}
	}
}

func (r *lockMovedRig) apply(h types.Hash) {
	r.f.setApplied(r.t, 14527898, h)
	r.fetcher.applied.Store(true)
}

// A build waits for the block of the lock, and a certificate moves the lock within the
// view. The leader builds on the new lock: at once when its block is applied, else at
// that block's import notice.
func TestParkedBuildFollowsTheLock(t *testing.T) {
	for _, applied := range []bool{true, false} {
		r := newLockMovedRig(t)
		r.s.triggerBlockProduction(4, r.f.sibling)
		if r.s.pendingProduction == nil {
			t.Fatal("the build does not wait for its parent")
		}
		if applied {
			r.apply(r.f.locked)
		}
		r.timeout(1, r.f.locked)
		r.run()
		if !applied {
			r.wantBuilds("parent not applied")
			asked := metricLeaderBuildLockMoved.Get()
			if r.s.buildOnMovedLock(4); metricLeaderBuildLockMoved.Get() != asked {
				t.Fatal("asked again while the build on the present lock waits")
			}
			r.apply(r.f.locked)
			r.s.NotifyBlockImported(r.f.locked, types.Hash{})
			r.s.retryBlockProduction()
		}
		r.wantBuilds("lock moved", r.f.locked)
		// The same QC again, and more wake-ups, ask for nothing.
		r.timeout(2, r.f.locked)
		r.run()
		r.s.retryBlockProduction()
		r.s.buildOnMovedLock(4)
		r.wantBuilds("lock unchanged")
	}
}

// A later certificate for the lock's own block raises the lock and changes no parent.
func TestLockRaisedOnItsOwnBlock(t *testing.T) {
	r := newLockMovedRig(t)
	r.timeout(1, r.f.sibling)
	if r.e.LockedQC().View != 3 || countOutputs(drainOutputs(r.out), OutputLockMoved, 0) != 0 {
		t.Fatal("a build was asked for though the lock's block is the same")
	}
	// Nor for a lock of the present view: no proposal in it could name that lock.
	r.timeoutQC(2, 4, r.f.locked)
	if r.e.LockedQC().View != 4 || r.e.CurrentView() != 4 || countOutputs(drainOutputs(r.out), OutputLockMoved, 0) != 0 {
		t.Fatalf("lock of view %d in view %d", r.e.LockedQC().View, r.e.CurrentView())
	}
}

// The build on the former lock ends as lost while the one on the present lock waits for
// its parent: it is not run again, and the waiting one stays.
func TestLostBuildOnTheFormerLock(t *testing.T) {
	r := newLockMovedRig(t)
	r.apply(r.f.sibling)
	r.s.triggerBlockProduction(4, r.f.sibling)
	r.wantBuilds("first", r.f.sibling)
	r.fetcher.applied.Store(false)
	r.f.setApplied(t, 14527897, r.f.committed)
	r.timeout(1, r.f.locked)
	r.run()
	r.s.retryLeaderBuild(r.f.sibling)
	if !r.s.pendingProduction.is(4, r.f.locked) {
		t.Fatal("the build on the lock does not wait any more")
	}
	r.apply(r.f.locked)
	r.s.NotifyBlockImported(r.f.locked, types.Hash{})
	r.s.retryBlockProduction()
	r.wantBuilds("the lock's block came", r.f.locked)
	// A lost build on the present lock still runs again.
	r.s.retryLeaderBuild(r.f.locked)
	r.wantBuilds("lost on the lock", r.f.locked)
}

// The build on the former lock is under way when the lock moves. Its block is dropped,
// the one on the present lock is proposed, and nothing after it.
func TestSealedBlockOnTheFormerLock(t *testing.T) {
	r := newLockMovedRig(t)
	r.apply(r.f.sibling)
	r.s.triggerBlockProduction(4, r.f.sibling)
	r.wantBuilds("first", r.f.sibling)
	r.apply(r.f.locked)
	r.timeout(1, r.f.locked)
	r.run()
	r.wantBuilds("lock moved", r.f.locked)

	ready := func(h, parent types.Hash) int {
		r.e.mu.Lock()
		r.e.rememberImported(h, parent)
		r.e.mu.Unlock()
		_ = r.e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h})
		return r.run()
	}
	if n := ready(types.Hash{0xA1}, r.f.sibling); n != 0 {
		t.Fatal("a block on the former lock was proposed")
	}
	if n := ready(types.Hash{0xA2}, r.f.locked); n != 1 {
		t.Fatalf("%d proposals of the block on the lock, want 1", n)
	}
	if n := ready(types.Hash{0xA3}, r.f.locked); n != 0 {
		t.Fatal("a second proposal in the view")
	}
	r.s.buildOnMovedLock(4)
	r.wantBuilds("after the proposal")
}

// The lock moves and no build may follow.
func TestMovedLockAsksForNoBuild(t *testing.T) {
	for name, set := range map[string]func(r *lockMovedRig){
		"not the leader": func(r *lockMovedRig) { r.e.myIndex = 1 },
		"removed":        func(r *lockMovedRig) { r.e.removed = true },
		"proposed":       func(r *lockMovedRig) { r.e.roundState.EnterVoting() },
		"halted":         func(r *lockMovedRig) { r.s.safetyHalted.Store(true) },
		"behind":         func(r *lockMovedRig) { r.fetcher.behind.Store(blockProductionSyncGate + 1) },
		"committed block not executed": func(r *lockMovedRig) {
			r.fetcher.applied.Store(false)
			r.s.unexecutedCommitHash, r.s.unexecutedCommitFailures = r.f.locked, committedUnexecutedRetryLimit
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLockMovedRig(t)
			r.apply(r.f.locked)
			set(r)
			r.timeout(2, r.f.locked)
			if got := r.e.LockedQC().BlockHash; got != r.f.locked {
				t.Fatal("the lock did not move")
			}
			r.run()
			r.wantBuilds(name)
		})
	}
}

// Between the engine's output and the output loop the view, the phase or the lock may
// change again: the service decides on the present state.
func TestMovedLockIsJudgedWhenHandled(t *testing.T) {
	r := newLockMovedRig(t)
	r.apply(r.f.locked)
	r.timeout(1, r.f.locked)
	r.e.mu.Lock()
	r.e.roundState.EnterVoting()
	r.e.mu.Unlock()
	r.run()
	r.wantBuilds("proposed meanwhile")
}

// Profile 1: a view is not reserved for a block on the former lock, so the one on the
// present lock leaves; after it no other.
func TestViewIsNotReservedForTheFormerLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out := newP1Engine(t, setup, 0)
	e.SetVoteJournal(&aaJournal{out: out, early: map[ViewNumber]bool{}})
	e.mu.Lock()
	if err := e.advanceToView(4); err != nil {
		t.Fatal(err)
	}
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 2, BlockHash: types.Hash{2}})
	e.mu.Unlock()
	stale, fresh, other := types.Hash{0xA1}, types.Hash{0xA2}, types.Hash{0xA3}
	e.noteProfile1Header(stale, 4, types.Hash{2})
	e.noteProfile1Header(fresh, 4, types.Hash{3})
	e.noteProfile1Header(other, 4, types.Hash{3})
	drainOutputs(out)
	qc := p1VoteQC(t, setup, p1TestIdentity, 3, types.Hash{3})
	if err := am38Deliver(t, e, am38Timeout(setup, e, 4, 1, qc)); err != nil {
		t.Fatal(err)
	}
	if n := countOutputs(drainOutputs(out), OutputLockMoved, 0); n != 1 {
		t.Fatalf("%d outputs for one change of the lock", n)
	}
	if got := e.ReserveSealedBlock(4, stale); got != "parent_not_locked" {
		t.Fatalf("block on the former lock: %q", got)
	}
	if got := e.ReserveSealedBlock(4, fresh); got != "" {
		t.Fatalf("block on the lock refused: %q", got)
	}
	if got := e.ReserveSealedBlock(4, other); got == "" {
		t.Fatal("a second block leaves for the view")
	}
	// The reserved block may leave again, whatever the lock is then.
	e.mu.Lock()
	lock := e.roundState.LockedQC().Clone()
	e.roundState.lockedQC.BlockHash = types.Hash{9}
	e.mu.Unlock()
	if got := e.ReserveSealedBlock(4, fresh); got != "" {
		t.Fatalf("the reserved block refused: %q", got)
	}
	e.mu.Lock()
	e.roundState.lockedQC = lock
	e.mu.Unlock()
	for _, h := range []types.Hash{stale, fresh, other} {
		if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h}); err != nil {
			t.Fatal(err)
		}
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgProposal); n != 1 {
		t.Fatalf("%d proposals in the view, want 1", n)
	}
}

// Profile 1: a block sealed ahead for the next view of the tenure has a parent that is
// not the lock's block yet, and its view is reserved.
func TestViewIsReservedAheadOfTheLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out := newP1Engine(t, setup, 0)
	e.SetVoteJournal(&aaJournal{out: out, early: map[ViewNumber]bool{}})
	e.mu.Lock()
	e.leaderTenure = 4
	if err := e.advanceToView(16); err != nil {
		t.Fatal(err)
	}
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 15, BlockHash: types.Hash{2}})
	e.mu.Unlock()
	if !e.LeadsView(16) || !e.LeadsView(17) {
		t.Fatal("not the leader of both views")
	}
	now, next := types.Hash{0xA1}, types.Hash{0xA2}
	e.noteProfile1Header(now, 16, types.Hash{2})
	e.noteProfile1Header(next, 17, now)
	if got := e.ReserveSealedBlock(16, now); got != "" {
		t.Fatalf("the block for the present view refused: %q", got)
	}
	if got := e.ReserveSealedBlock(17, next); got != "" {
		t.Fatalf("the block for the next view refused: %q", got)
	}
}

// Profile 1: at or below the vote floor the lock's move asks for no build.
func TestMovedLockBelowTheVoteFloor(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out := newP1Engine(t, setup, 0)
	e.mu.Lock()
	if err := e.advanceToView(4); err != nil {
		t.Fatal(err)
	}
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 2, BlockHash: types.Hash{2}})
	e.voteFloor = 4
	e.mu.Unlock()
	drainOutputs(out)
	qc := p1VoteQC(t, setup, p1TestIdentity, 3, types.Hash{3})
	if err := am38Deliver(t, e, am38Timeout(setup, e, 4, 1, qc)); err != nil {
		t.Fatal(err)
	}
	if e.LockedQC().View != 3 || countOutputs(drainOutputs(out), OutputLockMoved, 0) != 0 {
		t.Fatal("a build was asked for below the vote floor")
	}
}

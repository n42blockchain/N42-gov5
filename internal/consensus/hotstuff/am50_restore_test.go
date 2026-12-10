// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM48 1.5b restore with AM50 (a lock that cannot be checked) and AM50-1c
// (FAIL only on authoritative inputs), on a native chain with epochs of 10
// views: epoch 2 = views 21..30. Without an epoch record the node knows the
// genesis set exactly for epoch 0 only, so a lock in epoch 2 cannot be
// checked (AM50 item 1, case 1; case 2 is not applicable to gov5, 1b).

package hotstuff

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

const am50EpochLength = 10

type am50Env struct {
	s   *Service
	e   *ConsensusEngine
	out chan EngineOutput
}

// am50Start builds a fresh member engine (validator 0, epochs of 10) and a
// service over db and dataDir, runs prep on the engine, and recovers.
func am50Start(t *testing.T, setup *testSetup, db kv.RwDB, dataDir string) (*am50Env, error) {
	t.Helper()
	em := NewEpochManagerWithLength(setup.vs, am50EpochLength)
	out := make(chan EngineOutput, 1024)
	e := NewConsensusEngineWithEpochManager(0, setup.keys[0], em, 1000, 10000, out)
	e.SetSelfAddress(setup.validators[0].Address)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Service{engine: &HotStuff{engine: e, dataDir: dataDir}, db: db, ctx: ctx, cancel: cancel}
	e.SetRestoreFailureSink(s.restoreFailureSink)
	err := s.recoverState()
	e.SetVoteJournal(s)
	return &am50Env{s: s, e: e, out: out}, err
}

// am50LockView picks a lock view in epoch 2 whose next view validator 0
// leads, so the restarted node is the leader of its restart view.
func am50LockView(t *testing.T, setup *testSetup) ViewNumber {
	t.Helper()
	for l := ViewNumber(23); l < 30; l++ {
		if LeaderForView(l+1, setup.vs) == 0 {
			return l
		}
	}
	t.Fatal("no lock view")
	return 0
}

// am50Record is a record at view lock-2 (epoch 2) whose lock L is above it.
func am50Record(t *testing.T, setup *testSetup, lock ViewNumber) (*ConsensusState, QuorumCertificate) {
	l := *buildPaperTestQC(t, setup, lock, types.Hash{0x50, byte(lock)})
	return &ConsensusState{
		View: lock - 2, ConsecutiveTimeouts: 2,
		LockedQC: l, LastCommittedQC: GenesisQC(),
		LastVotedView: lock - 2, LastVotedHash: types.Hash{0x51},
	}, l
}

// am50Bigger is a 7-member set that contains setup's members first.
func am50Bigger(t *testing.T, setup *testSetup) []ValidatorInfo {
	extra := newTestSetup(t, 3)
	return append(append([]ValidatorInfo(nil), setup.validators...), extra.validators...)
}

func am50Save(t *testing.T, db kv.RwDB, f func(tx kv.RwTx) error) {
	t.Helper()
	if err := db.Update(context.Background(), f); err != nil {
		t.Fatal(err)
	}
}

func am50Marks(e *ConsensusEngine) (lock, committed bool) { return e.RestoreMarks() }

// AM50 items 1-2, 5: a lock above the view whose set is not known exactly
// is kept as the lock, marked, and sets the view to L.view+1 (journalled
// first, c reset); WARN + counter.
func TestAM50UnknownSetMarksTheLockAndEntersAboveIt(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, l := am50Record(t, setup, lockView)
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	before := metricAM50Marked.Get()

	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatalf("start refused: %v", err)
	}
	restartAssert(t, env.e, lockView+1, l, GenesisQC(), 0)
	if lock, _ := am50Marks(env.e); !lock {
		t.Fatal("lock not marked unverified")
	}
	if metricAM50Marked.Get() != before+1 {
		t.Fatal("counter not raised")
	}
	got := loadState(t, db)
	if got.View != lockView+1 || got.UnverifiedLockView != lockView || got.UnverifiedLockHash != l.BlockHash {
		t.Fatalf("restart entry and mark not journalled with the lock: view %d mark %d", got.View, got.UnverifiedLockView)
	}
	for _, o := range drainOutputs(env.out) { // nothing signed at restore
		if o.Message != nil {
			t.Fatalf("message %v sent at restore", o.Message.Type)
		}
	}
}

// AM50 item 6 / 1c: a lock checked against an EXACT set that fails still
// refuses the start, and the record is left as it was.
func TestAM50CheckedAndFailedStillRefuses(t *testing.T) {
	setup := newTestSetup(t, 4)
	t.Run("bad signature, genesis epoch", func(t *testing.T) {
		db := memdb.NewTestDB(t)
		l := *buildPaperTestQC(t, setup, 8, types.Hash{0x08})
		l.BlockHash = types.Hash{0x09} // signed over another block
		saveState(t, db, &ConsensusState{View: 5, LockedQC: l, LastCommittedQC: GenesisQC()})
		if _, err := am50Start(t, setup, db, ""); !errors.Is(err, ErrRestoreLockFailed) {
			t.Fatalf("start not refused: %v", err)
		}
		if got := loadState(t, db); got.View != 5 || got.UnverifiedLockView != 0 {
			t.Fatalf("refused start wrote the record: %+v", got)
		}
	})
	t.Run("bitmap does not fit an exactly known set", func(t *testing.T) {
		db := memdb.NewTestDB(t)
		lockView := am50LockView(t, setup)
		st, _ := am50Record(t, setup, lockView)
		saveState(t, db, st)
		// The set of epoch 2 is known exactly: a 7-member record for epoch 2.
		am50Save(t, db, func(tx kv.RwTx) error { return SaveActiveEpoch(tx, 2, am50Bigger(t, setup), 2) })
		if _, err := am50Start(t, setup, db, ""); !errors.Is(err, ErrRestoreLockFailed) {
			t.Fatalf("start not refused: %v", err)
		}
	})
}

// AM50-1c (i): a set carried forward across an epoch boundary is not
// authoritative. A bitmap that does not fit it MARKS the lock, it does not
// refuse the start.
func TestAM50CarriedForwardSetBitmapMismatchMarksNotRefuses(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, l := am50Record(t, setup, lockView)
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	// Epoch 1 changed the set to 7 members; epoch 2 carries it forward.
	am50Save(t, db, func(tx kv.RwTx) error { return SaveActiveEpoch(tx, 1, am50Bigger(t, setup), 2) })

	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatalf("a bitmap mismatch against a carried-forward set refused the start: %v", err)
	}
	restartAssert(t, env.e, lockView+1, l, GenesisQC(), 0)
	if lock, _ := am50Marks(env.e); !lock {
		t.Fatal("lock not marked")
	}
}

// AM50 item 5: set becomes known later -> verified -> mark cleared. Any
// event triggers the re-check.
func TestAM50SetKnownLaterVerifiesAndClearsTheMark(t *testing.T) {
	setup := newTestSetup(t, 4)
	st, _ := am50Record(t, setup, am50LockView(t, setup))
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	before := metricAM50Reverified.Get()
	env.e.mu.Lock()
	if err := env.e.epochManager.RestoreActiveSet(2, setup.validators, setup.f); err != nil {
		t.Fatal(err)
	}
	env.e.mu.Unlock()
	if lock, _ := am50Marks(env.e); !lock {
		t.Fatal("cleared before any trigger")
	}
	if err := env.e.ProcessEvent(ConsensusEvent{Type: EventBlockRejected, Hash: types.Hash{0xee}}); err != nil {
		t.Fatal(err)
	}
	if lock, _ := am50Marks(env.e); lock {
		t.Fatal("mark not cleared once the set is known")
	}
	if metricAM50Reverified.Get() != before+1 {
		t.Fatal("re-verification not counted")
	}
	if err := env.e.RestoreLatched(); err != nil {
		t.Fatal(err)
	}
}

// Design lesson 3: a Decide for L's own block arrives STALE (the restart
// entered L.view+1); the re-check must still fire on it.
func TestAM50StaleDecideForTheLockBlockTriggersTheRecheck(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, l := am50Record(t, setup, lockView)
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	e := env.e
	e.mu.Lock()
	defer e.mu.Unlock()
	// The set becomes known without any event (no re-check ran yet).
	if err := e.epochManager.RestoreActiveSet(2, setup.validators, setup.f); err != nil {
		t.Fatal(err)
	}
	if !e.lockUnverifiedLocked() {
		t.Fatal("cleared early")
	}
	decide := &Decide{View: lockView, BlockHash: l.BlockHash, CommitQC: *buildPaperTestCommitQC(t, setup, lockView, l.BlockHash)}
	if decide.View >= e.roundState.CurrentView() {
		t.Fatal("the Decide is not stale")
	}
	if err := e.processDecide(decide); err != nil {
		t.Fatal(err)
	}
	if e.lockUnverifiedLocked() {
		t.Fatal("a stale Decide for L's block did not re-check L")
	}
}

// Design lesson 2: the mark is persisted with L, so a second restart (L is
// now below the view) does not forget it; once the set is known at a later
// restart it verifies there.
func TestAM50MarkSurvivesASecondRestart(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, l := am50Record(t, setup, lockView)
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	if _, err := am50Start(t, setup, db, ""); err != nil {
		t.Fatal(err)
	}
	// Crash, restart: L.view < V now.
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	restartAssert(t, env.e, lockView+1, l, GenesisQC(), 0)
	if lock, _ := am50Marks(env.e); !lock {
		t.Fatal("the second restart forgot the mark and trusts L unverified")
	}
	// Third restart with the set of epoch 2 known: verified, mark cleared.
	am50Save(t, db, func(tx kv.RwTx) error { return SaveActiveEpoch(tx, 2, setup.validators, setup.f) })
	env, err = am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if lock, _ := am50Marks(env.e); lock {
		t.Fatal("a known set did not clear the mark at restart")
	}
}

// AM50 item 4: a marked lock is never a proposal justify (no proposal, no
// production trigger); the node's own Timeout may carry it.
func TestAM50MarkedLockIsNoJustifyButRidesTheOwnTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, l := am50Record(t, setup, lockView)
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	e, s := env.e, env.s
	if !e.IsCurrentLeader() {
		t.Fatal("validator 0 does not lead the restart view")
	}
	s.triggerBlockProduction(e.CurrentView(), l.BlockHash)
	if s.pendingProduction != nil {
		t.Fatal("production triggered on an unverified lock")
	}
	blk := types.Hash{0xB0}
	e.mu.Lock()
	if err := e.onBlockReady(blk, types.Hash{}); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	if n := countOutputs(drainOutputs(env.out), OutputBroadcast, MsgProposal); n != 0 {
		t.Fatalf("%d proposals justified by an unverified lock", n)
	}

	// The own Timeout carries L as its high QC (receivers verify it).
	e.mu.Lock()
	if err := e.sendTimeout(e.roundState.CurrentView(), timeoutCauseTimer); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	var carried bool
	for _, o := range drainOutputs(env.out) {
		if o.Message != nil && o.Message.Type == MsgTimeout {
			tm := o.Message.Payload.(*TimeoutMessage)
			carried = tm.HighQC.View == l.View && tm.HighQC.BlockHash == l.BlockHash
		}
	}
	if !carried {
		t.Fatal("the own Timeout does not carry L")
	}
}

// Control for the test above: once L verifies, the leader proposes with it.
func TestAM50VerifiedLockIsTheJustifyAgain(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, l := am50Record(t, setup, lockView)
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	e := env.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.epochManager.RestoreActiveSet(2, setup.validators, setup.f); err != nil {
		t.Fatal(err)
	}
	if err := e.onBlockReady(types.Hash{0xB0}, types.Hash{}); err != nil {
		t.Fatal(err)
	}
	var justify *QuorumCertificate
	for _, o := range drainOutputs(env.out) {
		if o.Message != nil && o.Message.Type == MsgProposal {
			justify = &o.Message.Payload.(*Proposal).JustifyQC
		}
	}
	if justify == nil || justify.View != l.View || justify.BlockHash != l.BlockHash {
		t.Fatalf("no proposal justified by the verified lock: %+v", justify)
	}
}

// AM50 item 3 / lesson 1: a marked lock that fails a later check on
// authoritative inputs stops the engine: ERROR, durable marker, no output,
// the service context cancelled; and a real start with the marker present
// is refused before an engine is built.
func TestAM50LaterAuthoritativeFailureStopsAndRefusesTheNextStart(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, _ := am50Record(t, setup, lockView)
	db := memdb.NewTestDB(t)
	dir := t.TempDir()
	saveState(t, db, st)
	env, err := am50Start(t, setup, db, dir)
	if err != nil {
		t.Fatal(err)
	}
	// The set of epoch 2 becomes known exactly, and L does not fit it.
	env.e.mu.Lock()
	if err := env.e.epochManager.RestoreActiveSet(2, am50Bigger(t, setup), 2); err != nil {
		t.Fatal(err)
	}
	env.e.mu.Unlock()
	failed := metricAM50CheckFailed.Get()
	drainOutputs(env.out)
	if err := env.e.ProcessEvent(ConsensusEvent{Type: EventBlockRejected, Hash: types.Hash{0xee}}); !errors.Is(err, ErrRestoreLatched) {
		t.Fatalf("event after the failed re-check: %v", err)
	}
	if metricAM50CheckFailed.Get() != failed+1 {
		t.Fatal("failure not counted")
	}
	if err := env.e.RestoreLatched(); !errors.Is(err, ErrRestoreLatched) {
		t.Fatalf("latch: %v", err)
	}
	if _, err := os.Stat(RestoreFailureMarkerPath(dir)); err != nil {
		t.Fatalf("no durable marker: %v", err)
	}
	if !env.s.restoreHalted.Load() || env.s.ctx.Err() == nil {
		t.Fatal("the service did not stop")
	}
	if err := env.e.OnTimeout(); !errors.Is(err, ErrRestoreLatched) {
		t.Fatalf("timeout after the latch: %v", err)
	}
	if n := len(drainOutputs(env.out)); n != 0 {
		t.Fatalf("%d outputs after the latch", n)
	}

	// A real start on that datadir: InitEngine builds nothing, and
	// Service.Start refuses before recovery.
	h := New(nil, nil)
	h.SetDataDir(dir)
	h.Authorize(setup.validators[0].Address, setup.keys[0])
	if err := h.InitEngine(setup.validators, setup.f); !errors.Is(err, ErrRestoreFailureMarker) {
		t.Fatalf("InitEngine with the marker present: %v", err)
	}
	if h.Engine() != nil {
		t.Fatal("an engine was built with the marker present")
	}
	h2 := New(nil, nil)
	h2.Authorize(setup.validators[0].Address, setup.keys[0])
	if err := h2.InitEngine(setup.validators, setup.f); err != nil {
		t.Fatal(err)
	}
	h2.SetDataDir(dir) // e.g. an engine built by an older start path
	svc := NewService(h2, nil, db, "test", "test")
	t.Cleanup(svc.cancel)
	if err := svc.Start(); !errors.Is(err, ErrRestoreFailureMarker) {
		t.Fatalf("Service.Start with the marker present: %v", err)
	}
	if got := loadState(t, db); got.View != lockView+1 {
		t.Fatalf("a refused start touched the record: view %d", got.View)
	}
}

// A lock marked at an earlier restart that fails when its set is known at
// a later restart refuses that start and writes the durable marker.
func TestAM50MarkedLockFailingAtALaterRestartWritesTheMarker(t *testing.T) {
	setup := newTestSetup(t, 4)
	st, _ := am50Record(t, setup, am50LockView(t, setup))
	db := memdb.NewTestDB(t)
	dir := t.TempDir()
	saveState(t, db, st)
	if _, err := am50Start(t, setup, db, dir); err != nil {
		t.Fatal(err)
	}
	am50Save(t, db, func(tx kv.RwTx) error { return SaveActiveEpoch(tx, 2, am50Bigger(t, setup), 2) })
	if _, err := am50Start(t, setup, db, dir); !errors.Is(err, ErrRestoreLockFailed) {
		t.Fatalf("start not refused: %v", err)
	}
	if err := CheckRestoreFailureMarker(dir); !errors.Is(err, ErrRestoreFailureMarker) {
		t.Fatalf("no marker after an authoritative failure: %v", err)
	}
}

// AM50 7a: a committed QC above the view whose set is not known is marked,
// does not set the view, and is kept out of production.
func TestAM50UncheckableCommittedQCMarkedAndNotSettingTheView(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	c := *buildPaperTestCommitQC(t, setup, lockView, types.Hash{0xC0})
	st := &ConsensusState{View: lockView - 2, ConsecutiveTimeouts: 2, LockedQC: GenesisQC(), LastCommittedQC: c}
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	restartAssert(t, env.e, lockView-2, GenesisQC(), c, 2)
	if _, committed := am50Marks(env.e); !committed {
		t.Fatal("committed QC not marked")
	}
	if got := loadState(t, db); got.UnverifiedCommitView != c.View {
		t.Fatalf("committed mark not journalled: %+v", got)
	}
	if r := env.e.RestoreProductionRefused(); r != "am50_unverified_committed_qc" {
		t.Fatalf("production refusal %q", r)
	}
}

// AM50 item 7: profile 1 never takes the path. Fixed membership makes every
// lookup exact, at any view (next epoch, far future), so a lock above the
// view either verifies or refuses; it is never marked.
func TestAM50FixedMembershipNeverTakesTheUnverifiedPath(t *testing.T) {
	setup := newTestSetup(t, 4)
	em := NewEpochManagerWithLength(setup.vs, 21)
	e := NewConsensusEngineWithEpochManager(0, setup.keys[0], em, 1000, 10000, make(chan EngineOutput, 16))
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	em.SetFixedSet()
	for _, lv := range []ViewNumber{22, 43, 1000, 1_000_000} {
		e.mu.Lock()
		if _, ok := e.exactSetForViewLocked(lv); !ok {
			t.Fatalf("view %d: set not exact under fixed membership", lv)
		}
		// The epoch manager alone (no profile-1 shortcut) agrees.
		if _, ok := em.ExactValidatorSetForView(uint64(lv)); !ok {
			t.Fatalf("view %d: a fixed set is not exact in the epoch manager", lv)
		}
		h := types.Hash{0x7a, byte(lv)}
		good := p1QC(t, setup.keys, setup.vs, lv, h, H2V4VoteSigningMessage(p1TestIdentity, lv, h), 0, 1, 2)
		plan, err := e.planRestartLocked(&ConsensusState{View: 5, LockedQC: good, LastCommittedQC: GenesisQC()})
		if err != nil || plan.lockMark.isSet() || plan.view != lv+1 {
			t.Fatalf("view %d: plan %+v err %v", lv, plan, err)
		}
		bad := good
		bad.Signers = append(append([]bool(nil), bad.Signers...), true) // does not fit the set
		plan, err = e.planRestartLocked(&ConsensusState{View: 5, LockedQC: bad, LastCommittedQC: GenesisQC()})
		if err == nil || plan.lockMark.isSet() {
			t.Fatalf("view %d: a wrong bitmap was not refused: plan %+v err %v", lv, plan, err)
		}
		e.mu.Unlock()
	}
}

// AM50 item 7 as code (lesson 4): a profile-1 node that restores any
// unverified mark refuses to start.
func TestAM50Profile1RestoringAMarkRefusesTheStart(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, which := range []string{"lock", "committed"} {
		t.Run(which, func(t *testing.T) {
			h := types.Hash{0x7b}
			qc := p1QC(t, setup.keys, setup.vs, 9, h, H2V4VoteSigningMessage(p1TestIdentity, 9, h), 0, 1, 2)
			st := &ConsensusState{View: 10, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}
			if which == "lock" {
				st.LockedQC, st.UnverifiedLockView, st.UnverifiedLockHash = qc, qc.View, qc.BlockHash
			} else {
				st.LastCommittedQC, st.UnverifiedCommitView, st.UnverifiedCommitHash = qc, qc.View, qc.BlockHash
			}
			db := memdb.NewTestDB(t)
			saveState(t, db, st)
			e, _ := newP1Engine(t, setup, 0)
			s := &Service{engine: &HotStuff{engine: e}, db: db, ctx: context.Background()}
			if err := s.recoverState(); !errors.Is(err, ErrProfile1UnverifiedMark) {
				t.Fatalf("profile-1 start with a mark: %v", err)
			}
		})
	}
}

// A marked QC is never offered as held by the view-report and view-cert
// servers.
func TestAM50MarkedQCNotOfferedAsHeld(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	h := types.Hash{0x7c}
	qc := p1QC(t, setup.keys, setup.vs, 9, h, H2V4VoteSigningMessage(p1TestIdentity, 9, h), 0, 1, 2)
	e.RestoreState(10, qc, GenesisQC(), 0)
	e.mu.Lock()
	defer e.mu.Unlock()
	held := func() int { return len(e.heldViewReportCertsLocked(false)) }
	n := held()
	e.lockMark = markOf(&qc)
	if held() != n-1 {
		t.Fatalf("a marked lock is still offered as held (%d of %d)", held(), n)
	}
}

// Review F6: a runtime latch whose failure marker cannot be written (the
// datadir is not writable) ends the process with a non-zero status.
func TestAM50MarkerWriteFailureExitsTheProcess(t *testing.T) {
	setup := newTestSetup(t, 4)
	st, _ := am50Record(t, setup, am50LockView(t, setup))
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	// A datadir that is a regular file: the marker cannot be created in it.
	notDir := filepath.Join(t.TempDir(), "datadir-is-a-file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	exited := -1
	prev := restoreFatalExit
	restoreFatalExit = func(code int) { exited = code }
	t.Cleanup(func() { restoreFatalExit = prev })

	env, err := am50Start(t, setup, db, notDir)
	if err != nil {
		t.Fatal(err)
	}
	env.e.mu.Lock()
	if err := env.e.epochManager.RestoreActiveSet(2, am50Bigger(t, setup), 2); err != nil {
		t.Fatal(err)
	}
	env.e.mu.Unlock()
	if err := env.e.ProcessEvent(ConsensusEvent{Type: EventBlockRejected, Hash: types.Hash{0xee}}); !errors.Is(err, ErrRestoreLatched) {
		t.Fatalf("event after the failed re-check: %v", err)
	}
	if exited != restoreFatalExitCode {
		t.Fatalf("process exit %d, want %d", exited, restoreFatalExitCode)
	}
	// Control: with a writable datadir the process does not exit.
	exited = -1
	env, err = am50Start(t, setup, memdbWith(t, st), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env.e.mu.Lock()
	_ = env.e.epochManager.RestoreActiveSet(2, am50Bigger(t, setup), 2)
	env.e.mu.Unlock()
	_ = env.e.ProcessEvent(ConsensusEvent{Type: EventBlockRejected, Hash: types.Hash{0xee}})
	if exited != -1 {
		t.Fatalf("exited %d with a written marker", exited)
	}
}

func memdbWith(t *testing.T, st *ConsensusState) kv.RwDB {
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	return db
}

// Review F7: a profile-1 start refused for a restore mark leaves both
// stores as they were (the guard runs before openVoteStore merges the vote
// store into chaindata).
func TestAM50Profile1MarkRefusalLeavesBothStores(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, where := range []string{"vote store", "chaindata"} {
		t.Run(where, func(t *testing.T) {
			db := memdb.NewTestDB(t)
			path := filepath.Join(t.TempDir(), "hotstuff-votes")
			for i := 0; i < 2; i++ {
				s, err := p1StartServiceVS(t, p1StartHotStuff(t, setup, false), db, path, true)
				if err != nil {
					t.Fatalf("clean start %d: %v", i, err)
				}
				s.Stop()
			}
			mark := func(tx kv.RwTx) error {
				st, err := LoadConsensusState(tx)
				if err != nil {
					return err
				}
				st.UnverifiedLockView, st.UnverifiedLockHash = st.LockedQC.View, st.LockedQC.BlockHash
				if st.LockedQC.View == 0 { // name a QC so the mark is written
					h := types.Hash{0x7f}
					st.LockedQC = p1QC(t, setup.keys, setup.vs, 3, h, H2V4VoteSigningMessage(p1TestIdentity, 3, h), 0, 1, 2)
					st.UnverifiedLockView, st.UnverifiedLockHash = 3, h
				}
				return SaveConsensusState(tx, st)
			}
			vdb := openTestVoteStore(t, path)
			if where == "vote store" {
				if err := vdb.Update(context.Background(), mark); err != nil {
					t.Fatal(err)
				}
			} else if err := db.Update(context.Background(), mark); err != nil {
				t.Fatal(err)
			}
			voteBefore := hotstuffStateDump(t, vdb)
			vdb.Close()
			mainBefore := hotstuffStateDump(t, db)

			_, err := p1StartServiceVS(t, p1StartHotStuff(t, setup, false), db, path, true)
			if !errors.Is(err, ErrProfile1UnverifiedMark) {
				t.Fatalf("Start = %v, want ErrProfile1UnverifiedMark", err)
			}
			if !sameDump(mainBefore, hotstuffStateDump(t, db)) {
				t.Fatal("refused start changed chaindata")
			}
			vdb = openTestVoteStore(t, path)
			defer vdb.Close()
			if !sameDump(voteBefore, hotstuffStateDump(t, vdb)) {
				t.Fatal("refused start changed the vote store")
			}
		})
	}
}

// Review demonstrations for fix/lowered-lock-restart-guard (c4d8837), not
// part of the branch. The scenario is the branch's own (restart_lock_lowered
// _test.go): B10 at v-2 was commit-voted by this node (and committed by the
// quorum), a Byzantine leader proposes the sibling B' at v justified by the
// older QC(v-3). Each test starts from a record the guard lets through and
// checks whether the restarted node votes for B'. A vote means the node's
// lock no longer protects B10.
package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// zzStart is am48TryStart with the guard ON and the operator floor given
// (floor < 0: not given).
func zzStart(t *testing.T, setup *testSetup, mode string, db kv.RwDB, floor int64) (*am48Node, error) {
	t.Helper()
	var e *ConsensusEngine
	var ch chan EngineOutput
	if mode == "p1" {
		e, ch = newP1Engine(t, setup, 0)
	} else {
		e, ch = newTestEngine(t, setup, 0)
		if mode == "legacy2p" {
			e.SetTwoPhaseVote(true)
		}
	}
	e.SetSelfAddress(setup.validators[0].Address)
	s := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
	t.Cleanup(func() { s.cancel(); s.closeVoteStore() })
	if floor >= 0 {
		if err := s.SetOperatorVoteFloor(uint64(floor)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.openVoteStore(); err != nil {
		return nil, err
	}
	if err := s.recoverState(); err != nil {
		return nil, err
	}
	e.SetVoteJournal(s)
	return &am48Node{s: s, e: e, ch: ch}, nil
}

// zzVotesForSibling delivers B'(v) justified by QC(v-3) and returns the
// node's Round-1 votes for it.
func zzVotesForSibling(t *testing.T, setup *testSetup, n *am48Node, mode string, v ViewNumber, qc9 QuorumCertificate) int {
	t.Helper()
	n.e.mu.Lock()
	if n.e.roundState.CurrentView() < v {
		// The view a peer's TC/QC brings it to (the restored record may sit lower).
		if err := n.e.advanceToView(v); err != nil {
			t.Fatal(err)
		}
	}
	n.e.mu.Unlock()
	drainOutputs(n.ch)
	am48Imported(n.e, mode, v-3, lgB9, am48Genesis)
	am48Imported(n.e, mode, v, lgBx, lgB9)
	if err := p1Deliver(n.e, MsgProposal, am48Proposal(setup, n.e, mode, v, lgBx, qc9)); err != nil {
		t.Logf("proposal B'(%d): %v", v, err)
	}
	return am48Outs(n.ch, v).vote
}

func zzCommitQC(t *testing.T, setup *testSetup, mode string, view ViewNumber, h types.Hash) QuorumCertificate {
	msg := CommitSigningMessage(view, h)
	if mode == "p1" {
		msg = H2V4CommitSigningMessage(p1TestIdentity, view, h, types.Hash{})
	}
	return p1QC(t, setup.keys, setup.vs, view, h, msg, 1, 2, 3)
}

// R1: lock and commit vote lowered together (an older copy of the whole
// record, e.g. a chaindata backup restored, or both fields edited). The
// guard compares the record with itself, so it passes, and B' is voted.
func TestZZGuardPassesConsistentlyLoweredRecord(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			qc9 := am48QC(t, setup, mode, v-3, lgB9)
			st := ConsensusState{View: v - 2, LockedQC: qc9, LastCommittedQC: GenesisQC(),
				LastVotedView: v - 3, LastVotedHash: lgB9, LastCommitVotedView: v - 3, LastCommitVotedHash: lgB9}
			db := memdb.NewTestDB(t)
			lgReplace(t, db, st)
			n, err := zzStart(t, setup, mode, db, 0)
			if err != nil {
				t.Fatalf("start refused: %v", err)
			}
			t.Logf("%s: started, lock view %d; votes for B'(%d): %d", mode, lgLock(t, n.e).View, v, zzVotesForSibling(t, setup, n, mode, v, qc9))
		})
	}
}

// R2: the record is gone (chaindata lost or rebuilt, or the consensus keys
// deleted with qs-hsreset) and the node is started the way the production
// script starts it, with --consensus.vote-floor. The floor is honest: the
// key signed nothing above v-2. No record, so the guard has nothing to
// compare; the lock is genesis and B'(v) above the floor is voted.
func TestZZGuardPassesDeletedRecordWithFloor(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			qc9 := am48QC(t, setup, mode, v-3, lgB9)
			db := memdb.NewTestDB(t)
			n, err := zzStart(t, setup, mode, db, int64(v-2))
			if err != nil {
				t.Fatalf("start refused: %v", err)
			}
			t.Logf("%s: started, lock view %d; votes for B'(%d): %d", mode, lgLock(t, n.e).View, v, zzVotesForSibling(t, setup, n, mode, v, qc9))
		})
	}
}

// R3: the record holds the committed QC of B10 (v-2) but a lock below it
// and no commit vote (a record written by a tool, or by a binary that did
// not journal commit votes). The guard only looks at the commit vote; the
// restart plan closes the gap: the verified C is above the lock, so the
// lock is raised to C (journalled), and B'(v) justified by QC(v-3) gets no
// vote in any mode.
func TestZZGuardPassesLockBelowCommittedQC(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			qc9 := am48QC(t, setup, mode, v-3, lgB9)
			c := zzCommitQC(t, setup, mode, v-2, lgB10)
			st := ConsensusState{View: v - 1, LockedQC: qc9, LastCommittedQC: c,
				LastVotedView: v - 2, LastVotedHash: lgB10}
			db := memdb.NewTestDB(t)
			lgReplace(t, db, st)
			before := metricLockRaisedToCommitted.Get()
			n, err := zzStart(t, setup, mode, db, 0)
			if err != nil {
				t.Fatalf("start refused: %v", err)
			}
			n.e.mu.Lock()
			lock, committed := n.e.roundState.LockedQC().Clone(), n.e.roundState.LastCommittedQC().Clone()
			n.e.mu.Unlock()
			if !rsSameQC(lock, c) || !rsSameQC(committed, c) {
				t.Fatalf("lock view %d committed view %d, want both C(%d)", lock.View, committed.View, c.View)
			}
			if got := metricLockRaisedToCommitted.Get(); got != before+1 {
				t.Fatalf("raise counter %d, want %d", got, before+1)
			}
			if rec := am48LoadRecord(t, db); !rsSameQC(rec.LockedQC, c) {
				t.Fatalf("raised lock not journalled: record lock view %d", rec.LockedQC.View)
			}
			if votes := zzVotesForSibling(t, setup, n, mode, v, qc9); votes != 0 {
				t.Fatalf("voted %d times for the sibling B'(%d)", votes, v)
			}
		})
	}
}

// An honest record (L >= C: L = C as after a Decide, or a PrepareQC lock
// above C) is restored as it is: no raise, the lock is the record's.
func TestZZHonestRecordLockNotRaised(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			c := zzCommitQC(t, setup, mode, v-2, lgB10)
			higher := am48QC(t, setup, mode, v-1, types.Hash{0xB1, 0x01})
			for _, l := range []QuorumCertificate{c, higher} {
				st := ConsensusState{View: v - 1, LockedQC: l, LastCommittedQC: c,
					LastVotedView: l.View, LastVotedHash: l.BlockHash}
				db := memdb.NewTestDB(t)
				lgReplace(t, db, st)
				before := metricLockRaisedToCommitted.Get()
				n, err := zzStart(t, setup, mode, db, 0)
				if err != nil {
					t.Fatalf("lock %d: start refused: %v", l.View, err)
				}
				if lock := lgLock(t, n.e); !rsSameQC(lock, l) {
					t.Fatalf("lock view %d, want the record's lock (%d)", lock.View, l.View)
				}
				if got := metricLockRaisedToCommitted.Get(); got != before {
					t.Fatalf("lock %d: raise counter moved on an honest record", l.View)
				}
			}
		})
	}
}

// Q3: the lowered record of the branch's own test (a) is refused whatever
// operator floor the start script passes (none, 0, below, at or above the
// commit vote): the guard runs before the floor is applied.
func TestZZGuardRefusalIndependentOfFloor(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		for _, floor := range []int64{-1, 0, int64(v - 3), int64(v - 2), int64(v + 5)} {
			qc9 := am48QC(t, setup, mode, v-3, lgB9)
			db := memdb.NewTestDB(t)
			lgReplace(t, db, lgRecord(v, qc9))
			if _, err := zzStart(t, setup, mode, db, floor); err == nil {
				t.Fatalf("%s floor %d: lowered record started", mode, floor)
			} else {
				lgRefused(t, err, qc9, v-2)
			}
		}
	}
}

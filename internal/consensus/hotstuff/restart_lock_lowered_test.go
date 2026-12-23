// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Restart lock guard (restart_lock_guard.go): a record whose lock was
// lowered below its own journalled commit vote is refused at start, honest
// records restart. The single chaindata copy (no N42_SEPARATE_VOTE_DB) is
// the primary mode, as run by the live fleet; the two-copy merge with the
// independent vote store is covered as well.
//
// Views, with v from am48Base (v-1, v, v+1 not led by validator 0):
// QC(v-3) certifies B9 (the "QC9" of the scenario), the node commit-voted
// B10 at v-2 (the "view 10", committed by the quorum) and a Byzantine
// leader proposes the sibling B' at v (the "view 12") justified by QC(v-3).

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

var (
	lgB9   = types.Hash{0x1C, 0x09} // certified by QC(v-3), the lowered lock
	lgB10  = types.Hash{0x1C, 0x10} // commit-voted at v-2 (committed by the quorum)
	lgB10x = types.Hash{0x1C, 0x1A} // another block at v-2 (equal-view mismatch)
	lgBx   = types.Hash{0x1C, 0x12} // B', the sibling proposed at v with justify QC(v-3)
)

var lgModes = []string{"legacy", "legacy2p", "p1"}

// lgRecord is a record at view v whose node prepare- and commit-voted B10
// at v-2 and holds lock.
func lgRecord(v ViewNumber, lock QuorumCertificate) ConsensusState {
	return ConsensusState{
		View: v, LockedQC: lock, LastCommittedQC: GenesisQC(),
		LastVotedView: v - 2, LastVotedHash: lgB10,
		LastCommitVotedView: v - 2, LastCommitVotedHash: lgB10,
	}
}

// lgReplace replaces the consensus record in db (delete, then save: no
// merge with what was there), as a damaged or edited record would be.
func lgReplace(t *testing.T, db kv.RwDB, st ConsensusState) {
	t.Helper()
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := tx.Delete(modules.HotStuffState, hotstuffStateKey); err != nil {
			return err
		}
		return SaveConsensusState(tx, &st)
	}); err != nil {
		t.Fatal(err)
	}
}

// lgStores starts a node once so the stores exist (the vote store with its
// identity and epoch record when separate) and crashes it.
func lgStores(t *testing.T, setup *testSetup, mode string, separate bool) (kv.RwDB, string) {
	t.Helper()
	db := memdb.NewTestDB(t)
	path := ""
	if separate {
		path = filepath.Join(t.TempDir(), "votes")
	}
	pre := am48Start(t, setup, mode, db, path)
	pre.s.persistState()
	pre.crash()
	return db, path
}

// lgReplaceVoteStore replaces the record of the independent vote store.
func lgReplaceVoteStore(t *testing.T, path string, st ConsensusState) {
	t.Helper()
	vdb := openCrashMain(t, path)
	defer vdb.Close()
	lgReplace(t, vdb, st)
}

func lgLock(t *testing.T, e *ConsensusEngine) QuorumCertificate {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.roundState.LockedQC().Clone()
}

// lgRefused asserts a refused start that names both views and hashes.
func lgRefused(t *testing.T, err error, lock QuorumCertificate, commitView ViewNumber) {
	t.Helper()
	if !errors.Is(err, ErrRestoreLockBelowCommitVote) {
		t.Fatalf("start: %v, want ErrRestoreLockBelowCommitVote", err)
	}
	msg := err.Error()
	for _, want := range []string{
		fmt.Sprintf("lock view %d block %x", lock.View, lock.BlockHash),
		fmt.Sprintf("commit vote view %d", commitView), fmt.Sprintf("%x", lgB10),
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("refusal %q does not name %q", msg, want)
		}
	}
}

// The production constructor (node.go builds the Service with NewService)
// leaves the test-only guard switch off, and a lowered record is refused
// through it.
func TestRestartLockGuardOnInProductionService(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	e, _ := newTestEngine(t, setup, 0)
	db := memdb.NewTestDB(t)
	s := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
	t.Cleanup(s.cancel)
	if s.restartLockGuardOff {
		t.Fatal("NewService built a Service with the restart lock guard off")
	}
	qc9 := am48QC(t, setup, "legacy", v-3, lgB9)
	lgReplace(t, db, lgRecord(v, qc9))
	lgRefused(t, s.recoverState(), qc9, v-2)
}

// (a) The lowered-lock scenario, single chaindata copy: the record holds
// the older valid QC(v-3) while its journal says the node commit-voted B10
// at v-2. Restoring it would let B'(v) justified by QC(v-3) pass the vote
// rule; the start is refused.
func TestRestartLockLoweredBelowCommitVoteRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			qc9 := am48QC(t, setup, mode, v-3, lgB9)
			db := memdb.NewTestDB(t)
			lgReplace(t, db, lgRecord(v, qc9))
			_, err := am48TryStart(t, setup, mode, db, "")
			lgRefused(t, err, qc9, v-2)
		})
	}
}

// (b) Equal views, different block: the lock is a QC at the commit vote's
// view for another block. Refused.
func TestRestartLockSameViewOtherBlockRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			qc10x := am48QC(t, setup, mode, v-2, lgB10x)
			db := memdb.NewTestDB(t)
			lgReplace(t, db, lgRecord(v, qc10x))
			_, err := am48TryStart(t, setup, mode, db, "")
			lgRefused(t, err, qc10x, v-2)
		})
	}
}

// (c) Honest restarts, single chaindata copy: the lock equal to the one
// journalled with the commit vote, and a lock above the commit vote. The
// restored lock then refuses B'(v) justified by QC(v-3), while the honest
// chain's next proposal in v is voted.
func TestRestartLockHonestRecordsStart(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		qc9 := am48QC(t, setup, mode, v-3, lgB9)
		qc10 := am48QC(t, setup, mode, v-2, lgB10)
		qcQ := am48QC(t, setup, mode, v-1, am48Q)
		for _, c := range []struct {
			name string
			lock QuorumCertificate
		}{
			{"lock_equals_commit_vote", qc10},
			{"lock_above_commit_vote", qcQ},
		} {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				start := func() *am48Node {
					db := memdb.NewTestDB(t)
					lgReplace(t, db, lgRecord(v, c.lock))
					n, err := am48TryStart(t, setup, mode, db, "")
					if err != nil {
						t.Fatalf("honest restart refused: %v", err)
					}
					if got := lgLock(t, n.e); got.View != c.lock.View || got.BlockHash != c.lock.BlockHash {
						t.Fatalf("restored lock (view %d, %x), want (view %d, %x)", got.View, got.BlockHash, c.lock.View, c.lock.BlockHash)
					}
					drainOutputs(n.ch)
					return n
				}

				n := start()
				am48Imported(n.e, mode, v-3, lgB9, am48Genesis)
				am48Imported(n.e, mode, v, lgBx, lgB9)
				if err := p1Deliver(n.e, MsgProposal, am48Proposal(setup, n.e, mode, v, lgBx, qc9)); err != nil {
					t.Logf("proposal B'(%d): %v", v, err)
				}
				if got := am48Outs(n.ch, v); got.vote != 0 || got.commit != 0 {
					t.Fatalf("restored lock voted for B'(%d) justified by QC(%d): %+v", v, v-3, got)
				}

				// Control: the same restart votes on the honest chain.
				n = start()
				if got := am48Deliver(t, setup, n, mode, "vote", v); got.vote != 1 {
					t.Fatalf("control: honest proposal at %d got %d votes, want 1", v, got.vote)
				}
			})
		}
	}
}

// (c) Honest restarts through the real journal, single chaindata copy: the
// node commit-votes B at v, the periodic snapshot runs (on profile 1 it
// writes the AM35-clamped lock), the node crashes and restarts.
func TestRestartLockAfterRealCommitVoteStarts(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			db := memdb.NewTestDB(t)
			n := am48Start(t, setup, mode, db, "")
			n.e.mu.Lock()
			if err := n.e.advanceToView(v); err != nil {
				n.e.mu.Unlock()
				t.Fatal(err)
			}
			n.e.mu.Unlock()
			drainOutputs(n.ch)
			if got := am48Deliver(t, setup, n, mode, "commit", v); got.commit != 1 {
				t.Fatalf("precondition: commit votes at %d = %d, want 1", v, got.commit)
			}
			n.s.persistState()
			n.crash()
			st := am48LoadRecord(t, db)
			if st.LastCommitVotedView != v || st.LockedQC.View < v {
				t.Fatalf("precondition: record lock view %d, commit vote view %d", st.LockedQC.View, st.LastCommitVotedView)
			}
			r, err := am48TryStart(t, setup, mode, db, "")
			if err != nil {
				t.Fatalf("honest restart refused: %v", err)
			}
			if got := lgLock(t, r.e); got.View != v || got.BlockHash != am48B {
				t.Fatalf("restored lock (view %d, %x), want (view %d, %x)", got.View, got.BlockHash, v, am48B)
			}
		})
	}
}

// The profile-1 AM35 clamp keeps the persisted lock below the in-memory
// one, but never below the commit vote: journalCommitVote writes the full
// lock and raises the persisted lock to it, so a later snapshot taken
// while memory holds a higher lock on a block that is not durable still
// passes the guard.
func TestRestartLockProfile1ClampStaysAtCommitVote(t *testing.T) {
	setup := newTestSetup(t, 4)
	blk, parent, higher := types.Hash{0xE2}, types.Hash{0xF2}, types.Hash{0xE3}
	e, ch := newP1Engine(t, setup, 0)
	j := &recordingJournal{}
	e.SetVoteJournal(j)
	pqc := &PrepareQCMsg{View: 1, BlockHash: blk, QC: p1VoteQC(t, setup, p1TestIdentity, 1, blk)}
	if err := p1Deliver(e, MsgPrepareQC, pqc); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, blk, parent)
	if n := p1Votes(ch, MsgCommitVote); n != 1 {
		t.Fatalf("commit votes = %d, want 1", n)
	}
	// A higher lock on a block this node does not hold durably.
	qc2 := p1VoteQC(t, setup, p1TestIdentity, 2, higher)
	e.mu.Lock()
	e.roundState.UpdateLockedQC(&qc2)
	e.mu.Unlock()

	snap := e.SnapshotState()
	if snap.LockedQC.View != 1 || snap.LockedQC.BlockHash != blk {
		t.Fatalf("precondition: clamped snapshot lock (view %d, %x), want the commit-vote lock", snap.LockedQC.View, snap.LockedQC.BlockHash)
	}
	if got := e.LockedQC(); got.View != 2 {
		t.Fatalf("precondition: in-memory lock view %d, want 2", got.View)
	}
	if err := checkRestoredLockCoversCommitVote(snap); err != nil {
		t.Fatalf("clamped honest snapshot refused: %v", err)
	}
	for i, st := range j.states {
		if err := checkRestoredLockCoversCommitVote(st); err != nil {
			t.Fatalf("journalled record %d refused: %v", i, err)
		}
	}

	// And through a restart from the clamped snapshot, single copy.
	db := memdb.NewTestDB(t)
	lgReplace(t, db, *snap)
	r, err := am48TryStart(t, setup, "p1", db, "")
	if err != nil {
		t.Fatalf("restart from the clamped snapshot refused: %v", err)
	}
	if got := lgLock(t, r.e); got.View != 1 || got.BlockHash != blk {
		t.Fatalf("restored lock (view %d, %x), want the commit-vote lock", got.View, got.BlockHash)
	}
}

// (d) Chaindata plus the independent vote store (N42_SEPARATE_VOTE_DB=1),
// one copy lowered: the store merge keeps the higher lock, so the start
// succeeds on the honest lock. Both copies lowered: refused.
func TestRestartLockLoweredOneCopyMergesHigher(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		qc9 := am48QC(t, setup, mode, v-3, lgB9)
		qc10 := am48QC(t, setup, mode, v-2, lgB10)
		for _, c := range []struct {
			name             string
			chaindata, votes QuorumCertificate
			refused          bool
		}{
			{"vote_store_lowered", qc10, qc9, false},
			{"chaindata_lowered", qc9, qc10, false},
			{"both_lowered", qc9, qc9, true},
		} {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				db, path := lgStores(t, setup, mode, true)
				lgReplace(t, db, lgRecord(v, c.chaindata))
				lgReplaceVoteStore(t, path, lgRecord(v, c.votes))
				n, err := am48TryStart(t, setup, mode, db, path)
				if c.refused {
					lgRefused(t, err, qc9, v-2)
					return
				}
				if err != nil {
					t.Fatalf("start with one lowered copy refused: %v", err)
				}
				if got := lgLock(t, n.e); got.View != qc10.View || got.BlockHash != lgB10 {
					t.Fatalf("restored lock (view %d, %x), want the higher copy (view %d)", got.View, got.BlockHash, qc10.View)
				}
				if st := am48LoadRecord(t, db); st.LockedQC.View != qc10.View || st.LockedQC.BlockHash != lgB10 {
					t.Fatalf("chaindata after the merge: lock (view %d, %x), want the higher copy", st.LockedQC.View, st.LockedQC.BlockHash)
				}
			})
		}
	}
}

// A Timeout, a view entry and a vote floor do not raise the commit-vote view the
// guard compares: a node that commit-voted at v and then timed out in several
// views starts again, and votes in both rounds of a later view.
func TestRestartLockAfterSeveralTimeoutsStartsAndVotes(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		for _, floor := range []ViewNumber{0, v + 2} {
			t.Run(fmt.Sprintf("%s/floor=%d", mode, floor), func(t *testing.T) {
				db := memdb.NewTestDB(t)
				n := am48Start(t, setup, mode, db, "")
				enter := func(e *ConsensusEngine, view ViewNumber) {
					t.Helper()
					e.mu.Lock()
					defer e.mu.Unlock()
					if err := e.advanceToView(view); err != nil {
						t.Fatal(err)
					}
				}
				enter(n.e, v)
				drainOutputs(n.ch)
				if got := am48Deliver(t, setup, n, mode, "commit", v); got.commit != 1 {
					t.Fatalf("precondition: %d commit votes at %d", got.commit, v)
				}
				for view := v; view <= v+3; view++ {
					if view > v {
						enter(n.e, view)
					}
					n.e.mu.Lock()
					err := n.e.sendTimeout(view, timeoutCauseTimer) // as the timer does
					n.e.mu.Unlock()
					if err != nil {
						t.Fatal(err)
					}
				}
				n.e.mu.Lock()
				n.e.voteFloor = floor
				n.e.mu.Unlock()
				n.s.persistState()
				n.crash()
				st := am48LoadRecord(t, db)
				if st.HighestTimeoutView != v+3 || st.VoteFloor != floor || st.LastCommitVotedView != v || st.LockedQC.View != v {
					t.Fatalf("record: timeout %d, floor %d, commit vote %d, lock %d; want %d, %d, %d, %d",
						st.HighestTimeoutView, st.VoteFloor, st.LastCommitVotedView, st.LockedQC.View, v+3, floor, v, v)
				}
				r, err := am48TryStart(t, setup, mode, db, "")
				if err != nil {
					t.Fatalf("restart refused: %v", err)
				}
				next := v + 4 // led by the member that led v
				if r.e.CurrentView() < next {
					enter(r.e, next)
				}
				drainOutputs(r.ch)
				if got := am48Deliver(t, setup, r, mode, "commit", next); got.vote != 1 || got.commit != 1 {
					t.Fatalf("view %d after the restart: %d votes and %d commit votes, want 1 and 1", next, got.vote, got.commit)
				}
			})
		}
	}
}

// C+E follow-up ruling (b): a persisted lock and the verified committed QC
// at the same view but for different blocks. The verified CommitQC wins:
// the lock is replaced by it and journalled like the raise of review R3.
package hotstuff

import (
	"fmt"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// svRecord: the node prepare-voted lgB10x at v-2 and holds PrepareQC(v-2)
// for it, while the record's committed QC is CommitQC(v-2) of lgB10. No
// commit vote is journalled (the guard has nothing to compare).
func svRecord(v ViewNumber, lock, c QuorumCertificate) ConsensusState {
	return ConsensusState{View: v - 1, LockedQC: lock, LastCommittedQC: c,
		LastVotedView: v - 2, LastVotedHash: lock.BlockHash}
}

// svVotesForChildOf delivers lgBx(v), a child of justify's block, justified
// by justify, and returns the node's Round-1 votes for it.
func svVotesForChildOf(t *testing.T, setup *testSetup, n *am48Node, mode string, v ViewNumber, justify QuorumCertificate) int {
	t.Helper()
	n.e.mu.Lock()
	if n.e.roundState.CurrentView() < v {
		if err := n.e.advanceToView(v); err != nil {
			t.Fatal(err)
		}
	}
	n.e.mu.Unlock()
	drainOutputs(n.ch)
	am48Imported(n.e, mode, justify.View, justify.BlockHash, am48Genesis)
	am48Imported(n.e, mode, v, lgBx, justify.BlockHash)
	if err := p1Deliver(n.e, MsgProposal, am48Proposal(setup, n.e, mode, v, lgBx, justify)); err != nil {
		t.Logf("proposal B'(%d): %v", v, err)
	}
	return am48Outs(n.ch, v).vote
}

func TestRestartLockReplacedBySameViewCommittedQC(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		for _, separate := range []bool{false, true} {
			name := mode + "/chaindata"
			if separate {
				name = mode + "/separate"
			}
			t.Run(name, func(t *testing.T) {
				lock := am48QC(t, setup, mode, v-2, lgB10x)
				c := zzCommitQC(t, setup, mode, v-2, lgB10)
				db, path := lgStores(t, setup, mode, separate)
				st := svRecord(v, lock, c)
				lgReplace(t, db, st)
				if separate {
					lgReplaceVoteStore(t, path, st)
				}
				replaced, raised := metricLockReplacedSameView.Get(), metricLockRaisedToCommitted.Get()
				n, err := am48TryStart(t, setup, mode, db, path)
				if err != nil {
					t.Fatalf("start refused: %v", err)
				}
				if got := lgLock(t, n.e); !rsSameQC(got, c) {
					t.Fatalf("lock view %d block %x, want C(%d) block %x", got.View, got.BlockHash, c.View, c.BlockHash)
				}
				if got := metricLockReplacedSameView.Get(); got != replaced+1 {
					t.Fatalf("same-view counter %d, want %d", got, replaced+1)
				}
				if got := metricLockRaisedToCommitted.Get(); got != raised {
					t.Fatalf("raise counter moved: %d, want %d", got, raised)
				}
				if rec := am48LoadRecord(t, db); !rsSameQC(rec.LockedQC, c) {
					t.Fatalf("replaced lock not journalled in chaindata: block %x", rec.LockedQC.BlockHash)
				}
				// No vote for a sibling of the committed block justified by a QC
				// below the replaced lock.
				qc9 := am48QC(t, setup, mode, v-3, lgB9)
				if votes := zzVotesForSibling(t, setup, n, mode, v, qc9); votes != 0 {
					t.Fatalf("voted %d times for the sibling B'(%d) justified by QC(%d)", votes, v, v-3)
				}
				if separate {
					n.crash()
					vdb := openCrashMain(t, path)
					rec := am48LoadRecord(t, vdb)
					vdb.Close()
					if !rsSameQC(rec.LockedQC, c) {
						t.Fatalf("replaced lock not journalled in the vote store: block %x", rec.LockedQC.BlockHash)
					}
				}
			})
		}
	}
}

// The residual of the view-only vote rule after the replacement: a child of
// the lock's old block justified by the old lock itself (justify view equal
// to the lock view) still passes it. That case is closed by the
// committed-head vote rule; this test records today's behaviour.
func TestRestartLockReplacedSameViewOldBlockChild(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			lock := am48QC(t, setup, mode, v-2, lgB10x)
			c := zzCommitQC(t, setup, mode, v-2, lgB10)
			db, path := lgStores(t, setup, mode, false)
			lgReplace(t, db, svRecord(v, lock, c))
			n, err := am48TryStart(t, setup, mode, db, path)
			if err != nil {
				t.Fatalf("start refused: %v", err)
			}
			t.Logf("%s: votes for a child of the old lock block at %d: %d", mode, v,
				svVotesForChildOf(t, setup, n, mode, v, lock))
		})
	}
}

// Same view and same block: nothing changes, the record's lock (the
// PrepareQC, a different certificate for the committed block) is kept.
func TestRestartLockSameViewSameBlockUnchanged(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			lock := am48QC(t, setup, mode, v-2, lgB10)
			c := zzCommitQC(t, setup, mode, v-2, lgB10)
			if rsSameQC(lock, c) {
				t.Fatal("fixture: the lock must be another certificate for the committed block")
			}
			db, path := lgStores(t, setup, mode, false)
			lgReplace(t, db, svRecord(v, lock, c))
			replaced, raised := metricLockReplacedSameView.Get(), metricLockRaisedToCommitted.Get()
			n, err := am48TryStart(t, setup, mode, db, path)
			if err != nil {
				t.Fatalf("start refused: %v", err)
			}
			if got := lgLock(t, n.e); !rsSameQC(got, lock) {
				t.Fatalf("lock view %d block %x, want the record's lock", got.View, got.BlockHash)
			}
			if metricLockReplacedSameView.Get() != replaced || metricLockRaisedToCommitted.Get() != raised {
				t.Fatal("a lock counter moved on an equal-view, equal-block record")
			}
			if rec := am48LoadRecord(t, db); !rsSameQC(rec.LockedQC, lock) {
				t.Fatalf("record lock changed to block %x", rec.LockedQC.BlockHash)
			}
		})
	}
}

// A crash between the two journal writes of the replacement leaves one
// store with lock = C and the other with the old lock. The vote store
// merge keeps the lock that is the verified committed QC, in either
// direction, and the start goes on with lock = C.
func TestRestartLockSameViewTornJournal(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		for _, voteStoreHasC := range []bool{true, false} {
			name := mode + "/chaindata-has-C"
			if voteStoreHasC {
				name = mode + "/votestore-has-C"
			}
			t.Run(name, func(t *testing.T) {
				lock := am48QC(t, setup, mode, v-2, lgB10x)
				c := zzCommitQC(t, setup, mode, v-2, lgB10)
				db, path := lgStores(t, setup, mode, true)
				oldRec, newRec := svRecord(v, lock, c), svRecord(v, c, c)
				newRec.LastVotedHash = lgB10x
				if voteStoreHasC {
					lgReplaceVoteStore(t, path, newRec)
					lgReplace(t, db, oldRec)
				} else {
					lgReplaceVoteStore(t, path, oldRec)
					lgReplace(t, db, newRec)
				}
				n, err := am48TryStart(t, setup, mode, db, path)
				if err != nil {
					t.Fatalf("start refused: %v", err)
				}
				if got := lgLock(t, n.e); !rsSameQC(got, c) {
					t.Fatalf("lock block %x, want C block %x", got.BlockHash, c.BlockHash)
				}
				if rec := am48LoadRecord(t, db); !rsSameQC(rec.LockedQC, c) {
					t.Fatalf("chaindata lock block %x, want C", rec.LockedQC.BlockHash)
				}
			})
		}
	}
}

// Without a check, or when the committed QC does not verify, two locks at
// one view for different blocks still conflict.
func TestMergeLockedQCSameViewNeedsVerifiedCommittedQC(t *testing.T) {
	c := QuorumCertificate{View: 7, BlockHash: types.Hash{0x07, 0x0C}, AggregateSignature: []byte{1}}
	other := QuorumCertificate{View: 7, BlockHash: types.Hash{0x07, 0x0A}, AggregateSignature: []byte{2}}
	state := &ConsensusState{View: 8, LockedQC: c, LastCommittedQC: c}
	prev := &ConsensusState{View: 8, LockedQC: other, LastCommittedQC: c}
	verifies := func(*QuorumCertificate) (bool, bool) { return true, true }
	fails := func(*QuorumCertificate) (bool, bool) { return false, true }
	unchecked := func(*QuorumCertificate) (bool, bool) { return false, false }
	for name, check := range map[string]committedQCCheck{"nil": nil, "fails": fails, "unchecked": unchecked} {
		if _, err := mergeConsensusStatesChecked(state, prev, check); err == nil ||
			!strings.Contains(err.Error(), "conflicting locked QCs") {
			t.Fatalf("%s check: merge %v, want a locked QC conflict", name, err)
		}
	}
	for _, pair := range [][2]*ConsensusState{{state, prev}, {prev, state}} {
		m, err := mergeConsensusStatesChecked(pair[0], pair[1], verifies)
		if err != nil {
			t.Fatalf("verified check: %v", err)
		}
		if !sameQC(&m.LockedQC, &c) {
			t.Fatalf("merged lock block %x, want the committed QC", m.LockedQC.BlockHash)
		}
	}
}

// svRecordCommitVoted is svRecord with a journalled commit vote at v-2 for
// the lock's block: the honest record of a node that commit-voted the old
// block before the restart replaced its lock.
func svRecordCommitVoted(v ViewNumber, lock, c QuorumCertificate) ConsensusState {
	st := svRecord(v, lock, c)
	st.LastCommitVotedView, st.LastCommitVotedHash = lock.View, lock.BlockHash
	return st
}

// A same-view replacement over a record whose commit vote names the old
// block journals lock = C(B') next to commit vote (v, B). The restart lock
// guard refuses that record at the next start, on purpose (see
// restart_lock_guard.go): the member stays down and is rebuilt by sync.
func TestRestartLockSameViewReplaceThenGuardRefusesNextStart(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		for _, separate := range []bool{false, true} {
			name := mode + "/chaindata"
			if separate {
				name = mode + "/separate"
			}
			t.Run(name, func(t *testing.T) {
				lock := am48QC(t, setup, mode, v-2, lgB10x)
				c := zzCommitQC(t, setup, mode, v-2, lgB10)
				db, path := lgStores(t, setup, mode, separate)
				st := svRecordCommitVoted(v, lock, c)
				lgReplace(t, db, st)
				if separate {
					lgReplaceVoteStore(t, path, st)
				}
				replaced := metricLockReplacedSameView.Get()
				n, err := am48TryStart(t, setup, mode, db, path)
				if err != nil {
					t.Fatalf("first start refused: %v", err)
				}
				if got := metricLockReplacedSameView.Get(); got != replaced+1 {
					t.Fatalf("same-view counter %d, want %d", got, replaced+1)
				}
				if got := lgLock(t, n.e); !rsSameQC(got, c) {
					t.Fatalf("lock block %x, want C block %x", got.BlockHash, c.BlockHash)
				}
				rec := am48LoadRecord(t, db)
				if !rsSameQC(rec.LockedQC, c) || rec.LastCommitVotedView != v-2 || rec.LastCommitVotedHash != lgB10x {
					t.Fatalf("journalled lock block %x, commit vote %d/%x; want C next to the old commit vote",
						rec.LockedQC.BlockHash, rec.LastCommitVotedView, rec.LastCommitVotedHash)
				}
				n.crash()
				_, err = am48TryStart(t, setup, mode, db, path)
				lgRefused(t, err, c, v-2)
			})
		}
	}
}

// The torn-journal case of the replacement over a commit-voted record: one
// store holds lock = C(B') with commit vote (v, B), the other the old
// record. The vote store merge keeps lock = C, so the guard refuses the
// next start in either direction.
func TestRestartLockSameViewTornJournalCommitVotedRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		for _, voteStoreHasC := range []bool{true, false} {
			name := mode + "/chaindata-has-C"
			if voteStoreHasC {
				name = mode + "/votestore-has-C"
			}
			t.Run(name, func(t *testing.T) {
				lock := am48QC(t, setup, mode, v-2, lgB10x)
				c := zzCommitQC(t, setup, mode, v-2, lgB10)
				db, path := lgStores(t, setup, mode, true)
				oldRec := svRecordCommitVoted(v, lock, c)
				newRec := oldRec
				newRec.LockedQC = c
				if voteStoreHasC {
					lgReplaceVoteStore(t, path, newRec)
					lgReplace(t, db, oldRec)
				} else {
					lgReplaceVoteStore(t, path, oldRec)
					lgReplace(t, db, newRec)
				}
				_, err := am48TryStart(t, setup, mode, db, path)
				lgRefused(t, err, c, v-2)
			})
		}
	}
}

// A Round-1/Prepare QC in the committed-QC field is not C, even when it
// verifies in its own domain: it neither replaces a same-view lock nor
// raises a lower one (Q1 of the follow-up review).
func TestRestartPrepareDomainQCIsNotCommitted(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		for _, lockView := range []ViewNumber{v - 2, v - 3} {
			t.Run(fmt.Sprintf("%s/lock%d", mode, v-lockView), func(t *testing.T) {
				lockHash := lgB10x
				if lockView == v-3 {
					lockHash = lgB9
				}
				lock := am48QC(t, setup, mode, lockView, lockHash)
				prep := am48QC(t, setup, mode, v-2, lgB10)
				db, path := lgStores(t, setup, mode, false)
				lgReplace(t, db, svRecord(v, lock, prep))
				replaced, raised := metricLockReplacedSameView.Get(), metricLockRaisedToCommitted.Get()
				n, err := am48TryStart(t, setup, mode, db, path)
				if err != nil {
					t.Fatalf("start refused: %v", err)
				}
				if got := lgLock(t, n.e); !rsSameQC(got, lock) {
					t.Fatalf("lock view %d block %x, want the record's lock", got.View, got.BlockHash)
				}
				if metricLockReplacedSameView.Get() != replaced || metricLockRaisedToCommitted.Get() != raised {
					t.Fatal("a Prepare QC in the committed-QC field moved a lock counter")
				}
				n.e.mu.Lock()
				installed := n.e.roundState.LastCommittedQC().Clone()
				n.e.mu.Unlock()
				if rsSameQC(installed, prep) {
					t.Fatal("a Prepare QC was installed as the committed QC")
				}
			})
		}
	}
}

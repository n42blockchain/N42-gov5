// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Restart restore: recoverState restores the lock, the last committed QC
// and c whenever a journal exists, whatever the journalled view. A fresh
// engine starts at view 1, so a journal at view 1 (a member that
// commit-voted in view 1 journals LockedQC = PrepareQC(1)) used to restore
// nothing and the member came back locked on the genesis QC.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

// restartSaveJournal writes st as the journal of base's datadir.
func restartSaveJournal(t *testing.T, base *Service, st *ConsensusState) {
	t.Helper()
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
		t.Fatal(err)
	}
}

// restartAssert checks the engine's view, lock, committed QC and c.
func restartAssert(t *testing.T, e *ConsensusEngine, view ViewNumber, lock, committed QuorumCertificate, c uint32) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	rs := e.roundState
	if got := rs.CurrentView(); got != view {
		t.Fatalf("view %d, want %d", got, view)
	}
	if got := rs.LockedQC(); got.View != lock.View || got.BlockHash != lock.BlockHash {
		t.Fatalf("lock (view %d, %x), want (view %d, %x)", got.View, got.BlockHash, lock.View, lock.BlockHash)
	}
	if got := rs.LastCommittedQC(); got.View != committed.View || got.BlockHash != committed.BlockHash {
		t.Fatalf("committed QC (view %d, %x), want (view %d, %x)", got.View, got.BlockHash, committed.View, committed.BlockHash)
	}
	if got := rs.ConsecutiveTimeouts(); got != c {
		t.Fatalf("c = %d, want %d", got, c)
	}
}

// restartPersistedLock reads the engine's persisted lock (AM35).
func restartPersistedLock(e *ConsensusEngine) QuorumCertificate {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.persistedLock.Clone()
}

// Fresh genesis, still in view 1: the member commit-voted in view 1 and
// timed out once. The restart must come back locked on PrepareQC(1), c = 1.
func TestRestartAtView1RestoresLockAndTimeouts(t *testing.T) {
	setup := newTestSetup(t, 4)
	b1 := types.Hash{0xB1}
	qc1 := *buildPaperTestQC(t, setup, 1, b1)
	for _, floor := range []bool{false, true} {
		name := "journal"
		if floor {
			name = "journal with an AM43 floor record"
		}
		t.Run(name, func(t *testing.T) {
			base, _ := newTestServiceWithDB(t, setup)
			st := &ConsensusState{
				View: 1, ConsecutiveTimeouts: 1,
				LockedQC: qc1, LastCommittedQC: GenesisQC(),
				LastVotedView: 1, LastVotedHash: b1,
				LastCommitVotedView: 1, LastCommitVotedHash: b1,
			}
			if floor {
				st.VoteFloor = 0 // a start with --consensus.vote-floor 0, restarted without it
			}
			restartSaveJournal(t, base, st)
			s, e, _ := e7aService(t, setup, base)
			if err := s.recoverState(); err != nil {
				t.Fatal(err)
			}
			restartAssert(t, e, 1, qc1, GenesisQC(), 1)
			if got := restartPersistedLock(e); got.View != 1 || got.BlockHash != b1 {
				t.Fatalf("persisted lock (view %d, %x), want the journalled lock", got.View, got.BlockHash)
			}
		})
	}
}

// The F1 safety scenario: a member locked on PrepareQC(1) for B1 restarts
// at view 1, enters view 2 by TC(1) whose highQC is the genesis QC, and
// receives the view-2 leader's proposal for a conflicting B1' justified by
// the genesis QC. It must not vote.
func TestRestartAtView1LockedMemberRefusesConflictingProposal(t *testing.T) {
	setup := newTestSetup(t, 4)
	b1, b1x := types.Hash{0xB1}, types.Hash{0xB1, 0x01}
	qc1 := *buildPaperTestQC(t, setup, 1, b1)
	if LeaderForView(2, setup.vs) == 0 {
		t.Fatal("validator 0 leads view 2; the scenario needs a follower")
	}
	base, _ := newTestServiceWithDB(t, setup)
	restartSaveJournal(t, base, &ConsensusState{
		View: 1, LockedQC: qc1, LastCommittedQC: GenesisQC(),
		LastVotedView: 1, LastVotedHash: b1,
		LastCommitVotedView: 1, LastCommitVotedHash: b1,
	})
	s, e, out := e7aService(t, setup, base)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}

	tc := buildPaperTestTC(t, setup, 1, GenesisQC())
	if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgNewView, Payload: signPaperTestNewView(setup, 2, *tc)}}); err != nil {
		t.Fatalf("NewView(2): %v", err)
	}
	if v := e.CurrentView(); v != 2 {
		t.Fatalf("view %d after TC(1), want 2", v)
	}
	drainOutputs(out)

	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: b1x}); err != nil {
		t.Fatalf("import B1': %v", err)
	}
	leader := LeaderForView(2, setup.vs)
	p := &Proposal{
		View: 2, BlockHash: b1x, JustifyQC: GenesisQC(), Proposer: leader,
		Signature: setup.keys[leader].Sign(SigningMessage(2, b1x)).Marshal(),
	}
	_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgProposal, Payload: p}})
	if n := countOutputs(drainOutputs(out), OutputSendToValidator, MsgVote); n != 0 {
		t.Fatalf("locked member voted %d time(s) for a view-2 block conflicting with its view-1 lock", n)
	}
	if lock := e.LockedQC(); lock.View != 1 || lock.BlockHash != b1 {
		t.Fatalf("lock (view %d, %x), want PrepareQC(1) for B1", lock.View, lock.BlockHash)
	}
}

// A continuation from replay output: the journal is ContinuationState of the
// head QC (view H + 1, lock = committed = QC(H)), here after a later restart
// with c = 2. Restored as before the fix.
func TestRestartHighViewContinuationRestores(t *testing.T) {
	setup := newTestSetup(t, 4)
	const h = 3_000_000
	head := types.Hash{0xAE}
	qcH := *buildPaperTestCommitQC(t, setup, h, head) // ContinuationState holds the head's CommitQC
	base, _ := newTestServiceWithDB(t, setup)
	restartSaveJournal(t, base, &ConsensusState{View: h + 1, ConsecutiveTimeouts: 2, LockedQC: qcH, LastCommittedQC: qcH})
	s, e, _ := e7aService(t, setup, base)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	restartAssert(t, e, h+1, qcH, qcH, 2)
}

// A CP1 (snapshot bundle) datadir restarted with a journal: the start view
// is max(journal view, q + 1). Either way the journalled lock, committed QC
// and c are restored.
func TestRestartCP1JournalRestores(t *testing.T) {
	setup := newTestSetup(t, 4)
	const q = 100
	cases := []struct {
		name     string
		view     ViewNumber // journalled view
		wantView ViewNumber
	}{
		{"journal view equals q + 1", q + 1, q + 1},
		{"journal view above q + 1", q + 7, q + 7},
		{"journal view below q + 1 (raised)", q - 3, q + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lockView := tc.view - 1
			lock := *buildPaperTestQC(t, setup, lockView, types.Hash{0x10, byte(lockView)})
			committed := *buildPaperTestCommitQC(t, setup, lockView-1, types.Hash{0x20, byte(lockView)})
			base, _ := newTestServiceWithDB(t, setup)
			cp1WriteQ(t, base, q)
			restartSaveJournal(t, base, &ConsensusState{
				View: tc.view, ConsecutiveTimeouts: 3, LockedQC: lock, LastCommittedQC: committed,
				VoteFloor: q + 2,
			})
			s, e, _ := e7aService(t, setup, base)
			if err := s.recoverState(); err != nil {
				t.Fatal(err)
			}
			restartAssert(t, e, tc.wantView, lock, committed, 3)
		})
	}
}

// RestoreState never moves the view backwards and never lowers the lock or
// the committed QC; c is the persisted one.
func TestRestoreStateNeverLowersViewOrLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	high := *buildPaperTestQC(t, setup, 8, types.Hash{0x08})
	e.RestoreState(10, high, high, 0)
	low := *buildPaperTestQC(t, setup, 3, types.Hash{0x03})
	e.RestoreState(5, low, low, 2)
	restartAssert(t, e, 10, high, high, 2)
	if got := restartPersistedLock(e); got.View != 8 {
		t.Fatalf("persisted lock view %d, want 8", got.View)
	}
}

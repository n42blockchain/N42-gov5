// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// p1UndecidedMember is a member whose committed head is known, with a
// journal, at view 2.
func p1UndecidedMember(t *testing.T) (*testSetup, *ConsensusEngine, chan EngineOutput, *recordingJournal, QuorumCertificate) {
	t.Helper()
	setup := newTestSetup(t, 4)
	e, out := newP1Engine(t, setup, 0)
	j := &recordingJournal{}
	e.SetVoteJournal(j)
	own := types.Hash{0xC1}
	p1Event(t, e, EventBlockImported, own, types.Hash{})
	head := p1CommitQC(t, setup, p1TestIdentity, 1, own)
	if err := p1Deliver(e, MsgDecide, &Decide{View: 1, BlockHash: own, CommitQC: head}); err != nil {
		t.Fatal(err)
	}
	if st := e.SnapshotState(); st.LastCommittedQC.BlockHash != own || st.LockedQC.BlockHash != own {
		t.Fatalf("record after the own commit: committed %x lock %x", st.LastCommittedQC.BlockHash[:2], st.LockedQC.BlockHash[:2])
	}
	drainOutputs(out)
	return setup, e, out, j, head
}

// A verified CommitQC for a block this member does not hold may name a chain
// it is not on (rehearsal C: 0 and 1 met a fork of the other members and
// wrote its lock and committed QC to disk, their head staying behind). The
// view and the in-memory lock follow the certificate; the durable record
// keeps the last pair known to be on the own chain until the block is here.
func TestP1UndecidedCommitStaysOutOfTheRecord(t *testing.T) {
	setup, e, _, j, own := p1UndecidedMember(t)
	unknown := types.Hash{0xF7}
	qc := p1CommitQC(t, setup, p1TestIdentity, 6, unknown)
	if err := p1Deliver(e, MsgDecide, &Decide{View: 6, BlockHash: unknown, CommitQC: qc}); err != nil {
		t.Fatal(err)
	}
	if lock, committed := e.LockedQC(), e.LastCommittedQC(); e.CurrentView() != 7 || lock.BlockHash != unknown || committed.BlockHash != unknown {
		t.Fatalf("in memory: view %d lock %x committed %x", e.CurrentView(), lock.BlockHash[:2], committed.BlockHash[:2])
	}
	for name, st := range map[string]*ConsensusState{"journalled view entry": j.last(t), "snapshot": e.SnapshotState()} {
		if st.View != 7 {
			t.Fatalf("%s: view %d, want 7", name, st.View)
		}
		if st.LastCommittedQC.BlockHash != own.BlockHash || st.LockedQC.BlockHash != own.BlockHash {
			t.Fatalf("%s holds committed %x lock %x of an undecided block, want the own %x", name,
				st.LastCommittedQC.BlockHash[:2], st.LockedQC.BlockHash[:2], own.BlockHash[:2])
		}
	}

	// The block arrives and executes on the own chain: decided.
	p1Executed(t, e, unknown, own.BlockHash)
	st := e.SnapshotState()
	if st.LastCommittedQC.BlockHash != unknown || st.LockedQC.BlockHash != unknown {
		t.Fatalf("decided block not in the record: committed %x lock %x", st.LastCommittedQC.BlockHash[:2], st.LockedQC.BlockHash[:2])
	}
	// Evicting it later never takes the record back.
	for i := 0; i < 2*MaxImportedBlocks; i++ {
		p1Executed(t, e, types.Hash{0xEE, byte(i)}, unknown)
	}
	if st := e.SnapshotState(); st.LastCommittedQC.BlockHash != unknown {
		t.Fatal("the durable committed QC went back")
	}
}

// The lock under this member's own commit vote was decided when it voted (the
// block was imported and durable), so an undecided certificate that follows
// never lowers it, and a restart from the record restores it.
func TestP1UndecidedCommitKeepsTheCommitVoteLock(t *testing.T) {
	setup, e, out, _, own := p1UndecidedMember(t)
	const v ViewNumber = 2
	voted := types.Hash{0xA2}
	leader := int(LeaderForViewWithTenure(v, setup.vs, 1))
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, voted, own, leader)); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockChecked, voted, own.BlockHash)
	p1Executed(t, e, voted, own.BlockHash)
	pqc := p1VoteQC(t, setup, p1TestIdentity, v, voted)
	if err := p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: v, BlockHash: voted, QC: pqc}); err != nil {
		t.Fatal(err)
	}
	if n := p1Votes(out, MsgCommitVote); n != 1 {
		t.Fatalf("%d commit votes, want 1", n)
	}

	unknown := types.Hash{0xF8}
	qc := p1CommitQC(t, setup, p1TestIdentity, 6, unknown)
	if err := p1Deliver(e, MsgDecide, &Decide{View: 6, BlockHash: unknown, CommitQC: qc}); err != nil {
		t.Fatal(err)
	}
	st := e.SnapshotState()
	if st.LockedQC.View != v || st.LockedQC.BlockHash != voted || st.LastCommitVotedHash != voted {
		t.Fatalf("record: lock view %d %x, commit vote %x; want the commit vote's lock", st.LockedQC.View, st.LockedQC.BlockHash[:2], st.LastCommitVotedHash[:2])
	}
	if err := checkRestoredLockCoversCommitVote(st); err != nil {
		t.Fatal(err)
	}
	r, _ := newP1Engine(t, setup, 0)
	r.RestoreState(st.View, st.LockedQC, st.LastCommittedQC, st.ConsecutiveTimeouts)
	if got := r.LockedQC(); got.View != v || got.BlockHash != voted {
		t.Fatalf("restarted with lock view %d %x", got.View, got.BlockHash[:2])
	}
}

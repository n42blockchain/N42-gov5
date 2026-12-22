// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// lineageProducer answers CommitLineage as the chain would.
type lineageProducer struct {
	BlockProducer
	onChain bool
	err     error
}

func (p *lineageProducer) CommitLineage(types.Hash) (bool, error) { return p.onChain, p.err }

func undecidedService(t *testing.T) (*Service, *ConsensusEngine, *lineageProducer, QuorumCertificate, types.Hash) {
	t.Helper()
	setup, e, _, _, own := p1UndecidedMember(t)
	unknown := types.Hash{0xF9}
	qc := p1CommitQC(t, setup, p1TestIdentity, 6, unknown)
	if err := p1Deliver(e, MsgDecide, &Decide{View: 6, BlockHash: unknown, CommitQC: qc}); err != nil {
		t.Fatal(err)
	}
	h := New(nil, nil)
	h.engine = e
	db := memdb.NewTestDB(t)
	p := &lineageProducer{}
	return &Service{engine: h, db: db, ctx: context.Background(), blockProducer: p}, e, p, own, unknown
}

func storedCommitted(t *testing.T, s *Service) types.Hash {
	t.Helper()
	var st *ConsensusState
	if err := s.db.View(s.ctx, func(tx kv.Tx) (err error) {
		st, err = LoadConsensusState(tx)
		return err
	}); err != nil || st == nil {
		t.Fatalf("record %v, err %v", st, err)
	}
	return st.LastCommittedQC.BlockHash
}

// Undecided: counted, shown, alarmed again and again, never written. Found on
// the own chain: written at once.
func TestUndecidedCommitIsReportedThenWritten(t *testing.T) {
	s, e, p, own, unknown := undecidedService(t)
	var w undecidedCommitWatch
	t0 := time.Now()
	total := metricUndecidedCommitTotal.Get()
	s.checkUndecidedCommit(&w, t0)
	s.checkUndecidedCommit(&w, t0.Add(undecidedCommitPoll))
	if got := metricUndecidedCommitTotal.Get() - total; got != 1 || metricUndecidedCommit.Get() != 1 || w.alarmed != t0 {
		t.Fatalf("counted %d, gauge %d, alarmed %v", got, metricUndecidedCommit.Get(), w.alarmed.Sub(t0))
	}
	for i := 1; i <= 3; i++ {
		now := t0.Add(time.Duration(i) * undecidedCommitAlarm)
		if s.checkUndecidedCommit(&w, now); w.alarmed != now || w.since != t0 {
			t.Fatalf("no alarm at %v", now.Sub(t0))
		}
	}
	s.persistState()
	if got := storedCommitted(t, s); got != own.BlockHash {
		t.Fatalf("the record names %x while undecided", got[:2])
	}

	p.onChain = true
	s.checkUndecidedCommit(&w, t0)
	if _, undecided := e.UndecidedCommit(); undecided || metricUndecidedCommit.Get() != 0 || !w.since.IsZero() || s.SafetyHalted() {
		t.Fatalf("still undecided %v, gauge %d, halted %v", undecided, metricUndecidedCommit.Get(), s.SafetyHalted())
	}
	if got := storedCommitted(t, s); got != unknown {
		t.Fatalf("the record names %x after the decision, want the committed block", got[:2])
	}
}

// A conflicting certificate halts the member and never reaches the record.
func TestUndecidedCommitThatConflictsHalts(t *testing.T) {
	s, _, p, own, unknown := undecidedService(t)
	p.err = &consensus.ConflictingCommitError{Target: unknown, TargetNumber: 11, Height: 9, Committed: own.BlockHash, Incoming: types.Hash{0xC9}}
	var w undecidedCommitWatch
	s.checkUndecidedCommit(&w, time.Now())
	if !s.SafetyHalted() {
		t.Fatal("a conflicting commit did not halt the member")
	}
	s.persistState()
	if got := storedCommitted(t, s); got != own.BlockHash {
		t.Fatalf("the conflicting block %x reached the record", got[:2])
	}
}

// restartedMember starts a member from a record written by another run.
func restartedMember(t *testing.T, setup *testSetup, st *ConsensusState, p *lineageProducer) (*Service, *ConsensusEngine) {
	t.Helper()
	base, _ := newTestServiceWithDB(t, setup)
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
		t.Fatal(err)
	}
	s, e, _ := e7aService(t, setup, base)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	s.blockProducer = p
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	return s, e
}

// A restart does not forget an undecided commit: the record carries it as the
// entry certificate only, and the member comes back with its lock, waits for
// its block before any block vote, alarms, and still does not write it as
// its own.
func TestUndecidedCommitSurvivesARestart(t *testing.T) {
	setup, e, _, _, own := p1UndecidedMember(t)
	unknown := types.Hash{0xF9}
	qc := p1CommitQC(t, setup, p1TestIdentity, 6, unknown)
	if err := p1Deliver(e, MsgDecide, &Decide{View: 6, BlockHash: unknown, CommitQC: qc}); err != nil {
		t.Fatal(err)
	}
	st := e.SnapshotState()
	if st.LastCommittedQC.BlockHash != own.BlockHash || st.EntryQC == nil || st.EntryQC.BlockHash != unknown {
		t.Fatalf("record: committed %x, entry %v", st.LastCommittedQC.BlockHash[:2], st.EntryQC)
	}

	p := &lineageProducer{}
	s, r := restartedMember(t, setup, st, p)
	lock, committed := r.LockedQC(), r.LastCommittedQC()
	if lock.BlockHash != unknown || committed.BlockHash != unknown || r.ch.restartCommitted != unknown {
		t.Fatalf("restarted with lock %x, committed %x, vote floor block %x", lock.BlockHash[:2], committed.BlockHash[:2], r.ch.restartCommitted[:2])
	}
	var w undecidedCommitWatch
	s.checkUndecidedCommit(&w, time.Now())
	if w.since.IsZero() || s.SafetyHalted() {
		t.Fatalf("after the restart: reported %v, halted %v", !w.since.IsZero(), s.SafetyHalted())
	}
	s.persistState()
	if got := storedCommitted(t, s); got != own.BlockHash {
		t.Fatalf("the record names %x while undecided", got[:2])
	}
	p.onChain = true
	s.checkUndecidedCommit(&w, time.Now())
	if got := storedCommitted(t, s); got != unknown {
		t.Fatalf("the record names %x after the decision", got[:2])
	}
}

// An entry certificate that is a PrepareQC commits nothing.
func TestRestartTakesNoPrepareQCAsCommitted(t *testing.T) {
	setup, e, _, _, own := p1UndecidedMember(t)
	st := e.SnapshotState()
	pqc := p1VoteQC(t, setup, p1TestIdentity, 6, types.Hash{0xF9})
	st.View, st.EntryQC = 7, &pqc
	_, r := restartedMember(t, setup, st, &lineageProducer{})
	if lock, committed := r.LockedQC(), r.LastCommittedQC(); committed.BlockHash != own.BlockHash || lock.BlockHash != own.BlockHash {
		t.Fatalf("restarted with lock %x, committed %x, want the own block", lock.BlockHash[:2], committed.BlockHash[:2])
	}
}

// A committed QC an older binary wrote may be foreign: it is checked at start
// like a fresh one.
func TestRestoredCommittedQCIsCheckedAtStart(t *testing.T) {
	foreign := types.Hash{0xF9}
	for _, conflict := range []bool{false, true} {
		setup := newTestSetup(t, 4)
		qc := p1CommitQC(t, setup, p1TestIdentity, 6, foreign)
		p := &lineageProducer{}
		if conflict {
			p.err = &consensus.ConflictingCommitError{Target: foreign, TargetNumber: 11, Height: 9, Committed: types.Hash{0xC1}, Incoming: types.Hash{0xC9}}
		}
		s, _ := restartedMember(t, setup, &ConsensusState{View: 7, LockedQC: qc, LastCommittedQC: qc}, p)
		var w undecidedCommitWatch
		s.checkUndecidedCommit(&w, time.Now())
		if s.SafetyHalted() != conflict || w.since.IsZero() != conflict {
			t.Fatalf("conflict %v: halted %v, reported %v", conflict, s.SafetyHalted(), !w.since.IsZero())
		}
		metricUndecidedCommit.Set(0)
	}
}

// A block whose early executed notice is not durable yet decides nothing.
func TestUndecidedCommitNeedsADurableBlock(t *testing.T) {
	_, e, _, own, unknown := undecidedService(t)
	e.mu.Lock()
	e.importedBlocks[unknown] = true
	if e.notDurable == nil {
		e.notDurable = map[types.Hash]bool{}
	}
	e.notDurable[unknown] = true
	e.mu.Unlock()
	if st := e.SnapshotState(); st.LastCommittedQC.BlockHash != own.BlockHash {
		t.Fatalf("the record names %x before its block is durable", st.LastCommittedQC.BlockHash[:2])
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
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
	conflict := p.err
	p.err = nil
	var w undecidedCommitWatch
	s.checkUndecidedCommit(&w, time.Now())
	if s.SafetyHalted() || metricUndecidedCommit.Get() != 1 {
		t.Fatalf("setup: halted %v, gauge %d, want an undecided commit", s.SafetyHalted(), metricUndecidedCommit.Get())
	}
	p.err = conflict
	s.checkUndecidedCommit(&w, time.Now())
	if !s.SafetyHalted() {
		t.Fatal("a conflicting commit did not halt the member")
	}
	s.checkUndecidedCommit(&w, time.Now())
	if metricUndecidedCommit.Get() != 0 {
		t.Fatal("the gauge still says undecided after the halt")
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
	st.HighestTimeoutView = max(st.HighestTimeoutView, 1) // without a signature it would abstain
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
	if lock.BlockHash != unknown || committed.BlockHash != unknown || r.ch.aboveMarker != unknown {
		t.Fatalf("restarted with lock %x, committed %x, vote floor block %x", lock.BlockHash[:2], committed.BlockHash[:2], r.ch.aboveMarker[:2])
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

// The entry slot of the record is taken by any higher QC; the undecided commit
// keeps its own slot, so a restart still finds it.
func TestUndecidedCommitOutlivesAHigherEntryQC(t *testing.T) {
	setup, e, _, _, own := p1UndecidedMember(t)
	unknown := types.Hash{0xF9}
	qc := p1CommitQC(t, setup, p1TestIdentity, 6, unknown)
	if err := p1Deliver(e, MsgDecide, &Decide{View: 6, BlockHash: unknown, CommitQC: qc}); err != nil {
		t.Fatal(err)
	}
	higher := p1VoteQC(t, setup, p1TestIdentity, 8, types.Hash{0xFA})
	if err := p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: 8, BlockHash: types.Hash{0xFA}, QC: higher}); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.keepEntryQCLocked(&higher)
	e.mu.Unlock()
	st := e.SnapshotState()
	if st.EntryQC == nil || st.EntryQC.View != 8 || st.UndecidedCommit == nil || st.UndecidedCommit.BlockHash != unknown {
		t.Fatalf("record: entry %v, undecided %v", st.EntryQC, st.UndecidedCommit)
	}
	s, r := restartedMember(t, setup, st, &lineageProducer{})
	if committed := r.LastCommittedQC(); committed.BlockHash != unknown || r.ch.aboveMarker != unknown {
		t.Fatalf("restarted with committed %x, vote floor block %x", committed.BlockHash[:2], r.ch.aboveMarker[:2])
	}

	// A stale record does not remove it; the decision does.
	load := func() *ConsensusState { return am43Load(t, s) }
	stale := &ConsensusState{View: 2, LockedQC: own, LastCommittedQC: own}
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error { return SaveConsensusState(tx, stale) }); err != nil {
		t.Fatal(err)
	}
	if got := load().UndecidedCommit; got == nil || got.BlockHash != unknown {
		t.Fatalf("a stale write left the undecided commit %v", got)
	}
	r.NoteCommittedOnOwnChain(unknown)
	s.persistState()
	if got := load(); got.UndecidedCommit != nil || got.LastCommittedQC.BlockHash != unknown {
		t.Fatalf("decided, but the record holds undecided %v, committed %x", got.UndecidedCommit, got.LastCommittedQC.BlockHash[:2])
	}
}

// A recorded undecided commit that is no CommitQC is dropped, on disk too.
func TestForgedUndecidedCommitIsDropped(t *testing.T) {
	setup, e, _, _, own := p1UndecidedMember(t)
	st := e.SnapshotState()
	prepare := p1VoteQC(t, setup, p1TestIdentity, 6, types.Hash{0xF9})
	st.View, st.UndecidedCommit = 7, &prepare
	s, r := restartedMember(t, setup, st, &lineageProducer{})
	if got := r.LastCommittedQC(); got.BlockHash != own.BlockHash {
		t.Fatalf("restarted with committed %x", got.BlockHash[:2])
	}
	if got := am43Load(t, s).UndecidedCommit; got != nil {
		t.Fatalf("the record still holds it at view %d", got.View)
	}
}

// A block whose write finished before the stop is applied: nothing announces
// it again, so the restart marks it as imported, and it is placed.
func TestRestoredCommitOfAnAppliedBlockIsImported(t *testing.T) {
	setup, e, _, _, own := p1UndecidedMember(t)
	b := &block.Header{ParentHash: own.BlockHash, Number: uint256.NewInt(2), Difficulty: uint256.NewInt(0)}
	qc := p1CommitQC(t, setup, p1TestIdentity, 6, b.Hash())
	if err := p1Deliver(e, MsgDecide, &Decide{View: 6, BlockHash: b.Hash(), CommitQC: qc}); err != nil {
		t.Fatal(err)
	}
	base, _ := newTestServiceWithDB(t, setup)
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, b)
		if err := rawdb.WriteQMDBApplied(tx, 2, b.Hash()); err != nil {
			return err
		}
		st := e.SnapshotState()
		st.HighestTimeoutView = 1
		return SaveConsensusState(tx, st)
	}); err != nil {
		t.Fatal(err)
	}
	s, r, _ := e7aService(t, setup, base)
	r.EnableH2V4(p1TestIdentity)
	r.SetProfile1(setup.vs)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if got, unplaced := r.UndecidedCommit(); unplaced || got.BlockHash != b.Hash() {
		t.Fatalf("committed %x, unplaced %v", got.BlockHash[:2], unplaced)
	}
}

// Start checks a restored commit before anything is served or sent: a
// conflict leaves the member halted, durably.
func TestStartHaltsOnARestoredConflict(t *testing.T) {
	setup := newTestSetup(t, 4)
	h := p1StartHotStuff(t, setup, false)
	dir := t.TempDir()
	h.SetDataDir(dir)
	identity := H2V4ChainIdentity{ChainID: h.chainConfig.ChainID.Uint64(), GenesisHash: p1StartGenesis}
	if err := h.EnableH2V4(identity); err != nil {
		t.Fatal(err)
	}
	foreign := types.Hash{0xF9}
	qc := p1CommitQC(t, setup, identity, 6, foreign)
	db := memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return SaveConsensusState(tx, &ConsensusState{View: 7, LockedQC: qc, LastCommittedQC: qc, HighestTimeoutView: 1})
	}); err != nil {
		t.Fatal(err)
	}
	p0, _ := hsTMocknetPair(t)
	s := NewService(h, p0, db, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc")
	s.SetH2V4Identity(identity)
	s.blockProducer = &lineageProducer{err: &consensus.ConflictingCommitError{Target: foreign, TargetNumber: 11, Height: 9}}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if !s.SafetyHalted() {
		t.Fatal("started without the halt")
	}
	if _, err := os.Stat(SafetyHaltFilePath(dir)); err != nil {
		t.Fatal(err)
	}
}

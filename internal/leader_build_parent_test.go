// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// siblingChain is block 1, committed, with the blocks a and c of height 2 on it.
// a is applied.
type siblingChain struct {
	t       *testing.T
	n       *p1Node
	b1      *block.Block
	a, c    *block.Block
	a3      *block.Block        // on a, not inserted
	base    rawdb.CommittedBase // the head is block 1
	alarmed uint64
}

func newSiblingChain(t *testing.T) *siblingChain { return newSiblingChainAt(t, 0, 0) }

// newSiblingChainAt is newSiblingChain with a and c so many views later.
func newSiblingChainAt(t *testing.T, laterA, laterC uint64) *siblingChain {
	t.Helper()
	f, _ := newP1SourceChain(t)
	s := &siblingChain{t: t, n: f.src}
	g := f.genesis.Header().(*block.Header)
	s.b1 = f.b.child(g, rawdb.ExecutedResult{Root: g.Root, ReceiptHash: g.ReceiptHash, Bloom: g.Bloom, GasUsed: g.GasUsed, RequestsHash: *g.RequestsHash}, nil)
	res := s.n.insert(t, s.b1)
	s.commit(s.b1)
	s.base = s.n.bc.CommittedBase()
	h := s.b1.Header().(*block.Header)
	f.b.skipped = laterA
	s.a = f.b.child(h, res, nil)
	f.b.skipped = laterC
	s.c = f.b.child(h, res, []*transaction.Transaction{f.b.sign(&types.Address{7}, 1, nil)})
	f.b.skipped = 0
	s.a3 = f.b.child(s.a.Header().(*block.Header), s.n.insert(t, s.a), nil)
	s.alarmed = metricForkedFromApplied.Get()
	return s
}

func (s *siblingChain) commit(b *block.Block) {
	s.t.Helper()
	if err := s.n.bc.CommitToCanonical(b.Hash()); err != nil {
		s.t.Fatal(err)
	}
}

// commitC brings block c from consensus, which reverts a, and commits it.
func (s *siblingChain) commitC() {
	s.t.Helper()
	if _, err := s.n.bc.InsertChainAuthorized([]block.IBlock{s.c}); err != nil {
		s.t.Fatal(err)
	}
	s.applied(s.c)
	s.commit(s.c)
}

func (s *siblingChain) applied(b *block.Block) {
	s.t.Helper()
	if n, h := cupApplied(s.t, s.n); h != b.Hash() {
		s.t.Fatalf("applied %d %x, want %d %x", n, h[:4], b.Number64().Uint64(), b.Hash().Bytes()[:4])
	}
}

// alarms checks the number of alarms, and that neither the applied nor the
// committed head left block c.
func (s *siblingChain) alarms(want uint64) {
	s.t.Helper()
	if got := metricForkedFromApplied.Get() - s.alarmed; got != want {
		s.t.Fatalf("%d alarms, want %d", got, want)
	}
	s.applied(s.c)
	if s.n.bc.CurrentBlock().Hash() != s.c.Hash() {
		s.t.Fatal("the committed head moved")
	}
}

func (s *siblingChain) passed(err error) {
	s.t.Helper()
	if s.n.bc.futureBlocks.Contains(s.a3.Hash()) {
		s.t.Fatal("the parent waits for another import")
	}
	if !errors.Is(err, ErrBuildPassed) {
		s.t.Fatalf("error %v, want %v", err, ErrBuildPassed)
	}
	if s.n.bc.futureBlocks.Contains(s.a.Hash()) {
		s.t.Fatal("the parent waits for another import")
	}
}

// A block committed before the applied state is moved to the build's parent ends
// the build without an alarm.
func TestBuildPassedBeforeTheAlign(t *testing.T) {
	s := newSiblingChain(t)
	s.commitC()
	counted := metricBuildPassed.Get()
	s.passed(s.n.bc.AlignForBuild(1, s.b1.Hash(), s.base)) // c is on the parent
	s.passed(s.n.bc.ImportBuildParent(s.a, s.base))        // c is beside the parent
	if got := metricBuildPassed.Get() - counted; got != 2 {
		t.Fatalf("%d passed builds counted, want 2", got)
	}
	s.alarms(0)
	// Also when the build on the committed parent was asked for after the commit,
	// as the retry of a lost build is.
	s.passed(s.n.bc.AlignForBuild(1, s.b1.Hash(), s.n.bc.CommittedBase()))
	s.alarms(0)
}

// The parent is the second block beside the committed chain. It is not left for a
// later import either.
func TestBuildPassedTwoBlocksBeside(t *testing.T) {
	s := newSiblingChain(t)
	s.n.insert(t, s.a3)
	s.commitC()
	s.passed(s.n.bc.ImportBuildParent(s.a3, s.base))
	s.alarms(0)
}

// The commit comes between the align and the import of the parent, and between
// the check of the import and its switch.
func TestBuildPassedDuringTheAlign(t *testing.T) {
	s := newSiblingChain(t)
	if _, err := s.n.bc.InsertChainAuthorized([]block.IBlock{s.c}); err != nil {
		t.Fatal(err)
	}
	if err := s.n.bc.AlignForBuild(2, s.a.Hash(), s.base); !errors.Is(err, consensus.ErrUnknownAncestor) {
		t.Fatalf("align to a parent beside the applied head: %v", err)
	}
	s.commit(s.c)
	s.passed(s.n.bc.ImportBuildParent(s.a, s.base))

	unlock := s.n.bc.lockForBuild(&leaderBuild{parent: s.a.Hash(), base: s.base})
	_, err := s.n.bc.insertChainNoted([]block.IBlock{s.a}, true)
	unlock()
	s.passed(err)
	s.alarms(0)
}

// prunedParent answers every block as one whose parent has no state.
type prunedParent struct{ Validator }

func (prunedParent) ValidateBody(block.IBlock) error { return ErrPrunedAncestor }

// The switch for a parent without state ends the build the same way.
func TestBuildPassedOnAPrunedAncestor(t *testing.T) {
	s := newSiblingChain(t)
	s.commitC()
	s.n.bc.validator = prunedParent{s.n.bc.validator}
	unlock := s.n.bc.lockForBuild(&leaderBuild{parent: s.a.Hash(), base: s.base})
	_, err := s.n.bc.insertChainNoted([]block.IBlock{s.a}, true)
	unlock()
	s.passed(err)
	s.alarms(0)
}

// The state was aligned to the parent, then another block is committed.
func TestBuildPassedAfterTheAlign(t *testing.T) {
	s := newSiblingChain(t)
	if err := s.n.bc.AlignForBuild(2, s.a.Hash(), s.base); err != nil {
		t.Fatal(err)
	}
	s.commitC()
	s.passed(s.n.bc.ImportBuildParent(s.a, s.base))
	s.alarms(0)
}

// A branch from consensus that would revert a committed block gives the alarm,
// whatever build ran before. So does a build that consensus asks for on a parent
// that was beside the committed chain already.
func TestForkFromConsensusGivesTheAlarm(t *testing.T) {
	s := newSiblingChain(t)
	s.commitC()
	s.passed(s.n.bc.ImportBuildParent(s.a, s.base))
	s.alarms(0)
	_, _ = s.n.bc.InsertChainAuthorized([]block.IBlock{s.a}) // the own block of a leader too
	s.alarms(1)
	if err := s.n.bc.AlignAppliedBranch(2, s.b1.Hash()); !errors.Is(err, consensus.ErrUnknownAncestor) {
		t.Fatalf("align below the committed head: %v", err)
	}
	s.alarms(2)
	if err := s.n.bc.ImportBuildParent(s.a, s.n.bc.CommittedBase()); errors.Is(err, ErrBuildPassed) {
		t.Fatal("a build on another chain than the committed one ended quietly")
	}
	s.alarms(3)
	if _, err := s.n.bc.InsertChain([]block.IBlock{s.a}); err != nil && !errors.Is(err, consensus.ErrUnknownAncestor) {
		t.Fatal(err)
	}
	s.alarms(3) // a passive import has no say
}

// A proposal from a lower view than the committed block at its height is refused
// without the alarm, also by the switch for a parent without state. One from a
// higher view gives it.
func TestLateProposalIsRefusedWithoutTheAlarm(t *testing.T) {
	s := newSiblingChainAt(t, 0, 1)
	s.commitC()
	_, _ = s.n.bc.InsertChainAuthorized([]block.IBlock{s.a})
	s.alarms(0)
	if err := s.n.bc.AlignAppliedBranch(2, s.b1.Hash()); !errors.Is(err, consensus.ErrUnknownAncestor) {
		t.Fatalf("align below the committed head: %v", err)
	}
	s.alarms(1) // no import, nothing says how old the branch is
	s.n.bc.validator = prunedParent{s.n.bc.validator}
	_, _ = s.n.bc.InsertChainAuthorized([]block.IBlock{s.a})
	s.alarms(1)

	s = newSiblingChainAt(t, 1, 0)
	s.commitC()
	_, _ = s.n.bc.InsertChainAuthorized([]block.IBlock{s.a})
	s.alarms(1)
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// executionProducer answers for the chain's own execution.
type executionProducer struct {
	lineageProducer
	refused  types.Hash
	evidence string
	err      error
	asked    int
	executed bool
	wants    types.Hash // OwnExecutionDiffers finds the block only if this is asked for
}

func (p *executionProducer) HasRefusedBlocks() bool { return p.refused != (types.Hash{}) }

func (p *executionProducer) RefusedCommit(commits []types.Hash) (types.Hash, types.Hash, error) {
	return p.refused, commits[len(commits)-1], nil
}

func (p *executionProducer) ExecutedHere(types.Hash) (bool, error) { return p.executed, nil }

func (p *executionProducer) OwnExecutionDiffers(commits []types.Hash) (types.Hash, types.Hash, string, error) {
	p.asked++
	if p.wants != (types.Hash{}) {
		if i := slices.Index(commits, p.wants); i < 0 {
			return types.Hash{}, types.Hash{}, "", nil
		}
		return p.refused, p.wants, p.evidence, p.err
	}
	return p.refused, commits[len(commits)-1], p.evidence, p.err
}

func executionService(t *testing.T) (*Service, *ConsensusEngine, *executionProducer) {
	t.Helper()
	s, e, _, _, _ := undecidedService(t)
	p := &executionProducer{refused: types.Hash{0xE1}}
	s.blockProducer, s.engine.dataDir = p, t.TempDir()
	s.guardExecution(e)
	return s, e, p
}

// next is a start of the member on the same stores.
func (p *executionProducer) next(t *testing.T, s *Service) *Service {
	t.Helper()
	n := &Service{engine: s.engine, db: s.db, ctx: s.ctx, blockProducer: p}
	n.restoreSafetyHalt(s.engine.dataDir)
	if err := n.restoreExecutionNote(s.engine.dataDir); err != nil {
		t.Fatal(err)
	}
	n.guardExecution(n.engine.Engine())
	return n
}

// mustBeSilent checks that nothing of the member leaves, and otherwise that it does.
func mustBeSilent(t *testing.T, s *Service, want bool) {
	t.Helper()
	report, answered := s.serveViewReport(NewViewReportServer(s.engine.Engine(), time.Nanosecond, nil))(types.Hash{1}, peer.ID("p"))
	for _, typ := range []EngineOutputType{OutputBroadcast, OutputSendToValidator, OutputSpeculativeBuild} {
		if got := s.haltDropsOutput(EngineOutput{Type: typ}); got != want {
			t.Fatalf("output %v dropped %v, want %v", typ, got, want)
		}
	}
	if want && (answered || report != nil) {
		t.Fatal("a view report leaves")
	}
}

// A committed block that the own execution refuses twice halts the member, over a
// restart too. Without the file it sends nothing until the block is on its chain.
func TestOwnExecutionRefusesACommit(t *testing.T) {
	for _, noted := range []bool{true, false} { // the note reached the database, or the file only
		s, _, p := executionService(t)
		var w undecidedCommitWatch
		p.evidence = "refused block: the evidence"
		s.checkUndecidedCommit(&w, time.Now())
		if !s.SafetyHalted() {
			t.Fatal("not halted")
		}
		mustBeSilent(t, s, true)
		file := SafetyHaltFilePath(s.engine.dataDir)
		body, err := os.ReadFile(file)
		for _, want := range []string{"Kind of halt: OWN EXECUTION DIFFERS.", p.evidence, "committed: view 6 block " + (types.Hash{0xF9}).Hex()} {
			if err != nil || !strings.Contains(string(body), want) {
				t.Fatalf("file %q, %v; want %q in it", body, err, want)
			}
		}
		if strings.Contains(strings.ToLower(string(body)), "mov") {
			t.Fatalf("the file speaks of moving it: %q", body)
		}
		if !noted {
			rsUpdate(t, s.db, func(tx kv.RwTx) error { return tx.Delete(modules.HotStuffState, ownExecutionKey) })
		}
		if s = p.next(t, s); !s.SafetyHalted() {
			t.Fatal("not halted after a restart")
		}
		if err := os.Rename(file, file+".moved"); err != nil {
			t.Fatal(err)
		}

		// The block is not here yet, then refused again.
		s, w = p.next(t, s), undecidedCommitWatch{}
		p.refused, p.evidence = types.Hash{}, ""
		s.checkUndecidedCommit(&w, time.Now())
		if s.SafetyHalted() {
			t.Fatal("halted without a check")
		}
		mustBeSilent(t, s, true)
		p.refused, p.evidence = types.Hash{0xE1}, "refused block: again"
		s.checkUndecidedCommit(&w, time.Now())
		if _, err := os.Stat(file); err != nil || !s.SafetyHalted() {
			t.Fatalf("refused again: halted %v, file %v", s.SafetyHalted(), err)
		}
		if err := os.Rename(file, file+".moved"); err != nil {
			t.Fatal(err)
		}

		// It is on the own chain, but came with a snapshot. Then the execution takes it.
		s, w = p.next(t, s), undecidedCommitWatch{}
		p.refused, p.evidence, p.onChain = types.Hash{}, "", true
		s.checkUndecidedCommit(&w, time.Now())
		mustBeSilent(t, s, true)
		if w.heldLogged.IsZero() {
			t.Fatal("no line about the block")
		}
		p.executed = true
		s.checkUndecidedCommit(&w, time.Now())
		mustBeSilent(t, s, false)
		s = p.next(t, s)
		mustBeSilent(t, s, false)
	}
}

// Without a verdict there is no halt. Until then the member signs nothing, and the
// question is not asked at each tick.
func TestOwnExecutionIsNotJudgedYet(t *testing.T) {
	s, e, p := executionService(t)
	var w undecidedCommitWatch
	now := time.Now()
	const why = "own_execution_refused_a_commit"
	p.err = errors.New("read")
	for range 3 {
		s.checkUndecidedCommit(&w, now)
	}
	if s.SafetyHalted() || p.asked != 1 || e.ProductionRefused(e.CurrentView()+1) != why {
		t.Fatalf("halted %v, asked %d, production %q", s.SafetyHalted(), p.asked, e.ProductionRefused(e.CurrentView()+1))
	}
	if _, err := os.Stat(SafetyHaltFilePath(s.engine.dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a halt file: %v", err)
	}
	mustBeSilent(t, s, true)
	p.err, p.refused, p.executed = nil, types.Hash{}, true // it was taken
	s.checkUndecidedCommit(&w, now.Add(undecidedCommitAlarm))
	mustBeSilent(t, s, false)
	if s.SafetyHalted() || p.asked != 2 || e.ProductionRefused(e.CurrentView()+1) == why {
		t.Fatalf("halted %v, asked %d, production %q", s.SafetyHalted(), p.asked, e.ProductionRefused(e.CurrentView()+1))
	}
}

// Once the execution has refused a committed block the next signature is refused, of
// whatever kind and before any check has run. Nothing gets into the record, and the
// question goes out at once.
func TestNothingIsSignedOverARefusedCommit(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	n.chain = &executionProducer{}
	n.mustStart(nil)
	n.commit(50)
	n.mustSign("a member without a refused block")
	n.chain.refused = types.Hash{0xE1}
	n.mustSign("a refused block that no commit leads to")

	n.decide(60)
	view, before := n.e.CurrentView(), loadState(t, n.db)
	if _, err := n.e.signLockedForTest(); !errors.Is(err, errExecutionWithholds) {
		t.Fatalf("%v, want refused", err)
	}
	if n.signs() || len(n.s.executionAsked) != 1 {
		t.Fatalf("a Timeout leaves, or no question: %d", len(n.s.executionAsked))
	}
	n.e.mu.Lock()
	voted := !n.e.voteRefusedAfterTimeout(view, "prepare")
	n.e.mu.Unlock()
	if why := n.e.ProductionRefused(view); voted || why != executionWithholds {
		t.Fatalf("votes %v, production %q", voted, why)
	}
	if report, err := n.e.BuildViewReport(types.Hash{1}); err == nil {
		t.Fatalf("a view report leaves: %x", report)
	}
	if st := loadState(t, n.db); st.highestSigned() != before.highestSigned() {
		t.Fatalf("the record names view %d as signed, before %d", st.highestSigned(), before.highestSigned())
	}
	n.chain.refused, n.chain.executed = types.Hash{}, true // taken
	n.s.checkUndecidedCommit(new(undecidedCommitWatch), time.Now())
	n.mustSign("the block was taken")
}

// lineageOf answers as the chain does: it finds block only by the names that lead to it.
type lineageOf struct {
	*executionProducer
	block   types.Hash
	by      []types.Hash
	unknown error // for all other names
}

func (p lineageOf) RefusedCommit(commits []types.Hash) (types.Hash, types.Hash, error) {
	for _, h := range p.by {
		if slices.Contains(commits, h) {
			return p.block, h, nil
		}
	}
	return types.Hash{}, types.Hash{}, p.unknown
}

func laterCommits(n *opNode, from ViewNumber, count int) {
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	for i := range count {
		n.e.noteUnplacedCommit(&QuorumCertificate{View: from + ViewNumber(i), BlockHash: types.Hash{0x77, byte(i >> 8), byte(i)}})
	}
}

// decide is commit for a block that is not here.
func (n *opNode) decide(view ViewNumber) {
	n.t.Helper()
	block := types.Hash{0x33, byte(view)}
	if err := p1Deliver(n.e, MsgDecide, &Decide{View: view, BlockHash: block, CommitQC: p1CommitQC(n.t, n.setup, p1TestIdentity, view, block)}); err != nil {
		n.t.Fatal(err)
	}
}

// Without a verdict the member stays silent, however many commits follow and over a
// restart, until it has executed the block.
func TestRefusedCommitIsKept(t *testing.T) {
	for _, separate := range []bool{false, true} {
		for name, refusedLast := range map[string]bool{"refused, then committed": false, "committed, then refused": true} {
			t.Run(fmt.Sprintf("%s/separate=%v", name, separate), func(t *testing.T) {
				n := ownRecordNode(t, separate)
				defer func() { n.stop() }()
				n.chain = &executionProducer{refused: types.Hash{0xE1}, err: errors.New("no verdict")}
				n.mustStart(nil)
				c := types.Hash{0x33, 60}
				chain := lineageOf{executionProducer: n.chain, block: types.Hash{0xE1}, by: []types.Hash{c}}
				gate := func(c ownExecutionChecker) {
					n.e.mu.Lock()
					n.e.execution.chain = c
					n.e.mu.Unlock()
				}
				if refusedLast {
					gate(nil)
				} else {
					gate(chain)
				}
				n.decide(60)
				if refusedLast {
					if note := loadNote(t, n.db); note != nil {
						t.Fatalf("a note before the refusal: %+v", note)
					}
					gate(chain)
					n.s.NotifyBlockRejected(types.Hash{0xE1})
				}
				// Before anything asks for a signature.
				if note := loadNote(t, n.db); note == nil || *note != (executionNote{Block: types.Hash{0xE1}, Commit: c, View: 60}) {
					t.Fatalf("note %+v", note)
				}
				laterCommits(n, 61, 4*maxUnplacedCommits+1)
				if n.signs() || n.s.SafetyHalted() {
					t.Fatal("signs, or is halted")
				}
				n.chain.refused = types.Hash{} // that list is in memory
				n.mustStart(nil)
				for range 2 {
					n.s.checkUndecidedCommit(new(undecidedCommitWatch), time.Now())
					if n.signs() || n.s.SafetyHalted() {
						t.Fatal("after a restart: signs, or is halted")
					}
				}
				n.chain.executed = true
				n.s.checkUndecidedCommit(new(undecidedCommitWatch), time.Now())
				n.mustSign("the block is executed")
				if note := loadNote(t, n.db); note != nil {
					t.Fatalf("note %+v", note)
				}
			})
		}
	}
}

func loadNote(t *testing.T, db kv.RoDB) (note *executionNote) {
	t.Helper()
	if err := db.View(context.Background(), func(tx kv.Tx) (err error) {
		note, err = loadExecutionNote(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return note
}

// After a restart the refused block comes again and is refused again: the member halts,
// whatever leads to it by then.
func TestKeptRefusalIsJudgedAfterARestart(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	n.chain = &executionProducer{refused: types.Hash{0xE1}, err: errors.New("no verdict")}
	n.mustStart(nil)
	n.decide(60)
	n.mustStart(nil)
	n.chain.err, n.chain.evidence, n.chain.wants = nil, "refused block: again", types.Hash{0xE1}
	n.s.checkUndecidedCommit(new(undecidedCommitWatch), time.Now())
	if !n.s.SafetyHalted() {
		t.Fatal("not halted")
	}
	n.haltFileSays("OWN EXECUTION DIFFERS")
	n.haltFileSays("committed: view 60 block " + (types.Hash{0x33, 60}).Hex())
}

// While it is not known whether a refused block is below a commit nothing is signed, and
// nothing is kept of that. A member that has refused nothing is never asked.
func TestUnknownRefusalWithholds(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	n.chain = &executionProducer{}
	n.mustStart(nil)
	n.commit(60)
	laterCommits(n, 61, 4*maxUnplacedCommits+1)
	n.mustSign("nothing was refused")
	unknown := lineageOf{executionProducer: &executionProducer{refused: types.Hash{0xE1}}, unknown: errors.New("not known")}
	n.e.mu.Lock()
	n.e.execution.chain = unknown
	n.e.mu.Unlock()
	if _, err := n.e.signLockedForTest(); !errors.Is(err, errExecutionWithholds) {
		t.Fatalf("%v, want refused", err)
	}
	if note := loadNote(t, n.db); note != nil {
		t.Fatalf("note %+v", note)
	}
	unknown.unknown = nil
	n.e.mu.Lock()
	n.e.execution.chain = unknown
	n.e.mu.Unlock()
	n.mustSign("it is not below a commit")
}

// The note could not be written: the member is silent all the same, and the timer writes it.
func TestRefusalIsNotedLater(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	n.chain = &executionProducer{refused: types.Hash{0xE1}, err: errors.New("no verdict")}
	n.mustStart(nil)
	left := 0
	main := n.s.db
	n.s.db = stoppingDB{main, &left}
	n.e.mu.Lock()
	n.e.noteUnplacedCommit(&QuorumCertificate{View: 60, BlockHash: types.Hash{0x60}})
	n.e.mu.Unlock()
	if note := loadNote(t, n.db); note != nil || !n.s.silenced() {
		t.Fatalf("note %+v, silent %v", note, n.s.silenced())
	}
	n.s.db = main
	n.s.checkUndecidedCommit(new(undecidedCommitWatch), time.Now())
	if note := loadNote(t, n.db); note == nil {
		t.Fatal("no note")
	}
}

// f+1 Timeouts of a later view do not make the member sign one there.
func TestNoTimeoutOfALaterViewOverARefusedCommit(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, refused := range []bool{false, true} {
		e, out, _ := v14Requester(t, setup, 3)
		e.mu.Lock()
		e.floorPending = false
		e.execution.held = func() bool { return refused }
		e.mu.Unlock()
		drainOutputs(out)
		for i := range 2 {
			if err := am38Deliver(t, e, am38Timeout(setup, e, 5, i, GenesisQC())); err != nil {
				t.Fatal(err)
			}
		}
		e.mu.Lock()
		phase, timedOut := e.roundState.Phase(), e.roundState.TimedOutInView(5)
		e.mu.Unlock()
		sent := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout)
		if e.CurrentView() < 5 || timedOut == refused || (sent == 0) != refused {
			t.Fatalf("refused %v: view %d, phase %v, timed out %v, %d Timeouts", refused, e.CurrentView(), phase, timedOut, sent)
		}
	}
}

// A member that is halted for its execution goes on listening. The first own message that
// is not in its record is kept with its view, further ones raise that; after the halt the
// member waits for a commit above it.
func TestOwnMessageWhileHaltedForTheExecution(t *testing.T) {
	const V = 90
	for _, separate := range []bool{false, true} {
		for _, moved := range []bool{false, true} { // heard without the file, before the block is executed
			n := ownRecordNode(t, separate)
			n.chain = &executionProducer{}
			n.mustStart(nil)
			n.s.haltOnOwnExecution(n.dir, &executionNote{Block: types.Hash{0xE1}, Commit: types.Hash{0xF9}, View: 60}, "refused block: evidence")
			n.haltFileSays("OWN EXECUTION DIFFERS")
			if moved {
				n.withoutHaltFile()
			}
			if n.signs() {
				t.Fatal("signs")
			}
			n.hears(MsgVote, V, types.Hash{0x90})
			n.hears(MsgVote, V+2, types.Hash{0x92})
			if o := n.note(); o == nil || o.View != V || o.Above != V+2 || !o.First || o.Halt != ownHaltNone {
				t.Fatalf("note %+v", o)
			}
			if !moved {
				n.withoutHaltFile()
			}
			n.mustStart(nil)
			n.chain.executed = true
			n.s.checkUndecidedCommit(new(undecidedCommitWatch), time.Now())
			if n.s.silenced() {
				t.Fatal("the halt for the execution stands")
			}
			n.mustAbstain("after the halt for the execution")
			n.comesBack(V + 2)
			n.stop()
		}
	}
}

// A double signature heard meanwhile halts too, and stays when the other halt has ended.
func TestDoubleSignatureWhileHaltedForTheExecution(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	n.chain = &executionProducer{}
	n.mustStart(nil)
	n.s.haltOnOwnExecution(n.dir, &executionNote{Block: types.Hash{0xE1}, Commit: types.Hash{0xF9}, View: 60}, "refused block: evidence")
	n.hears(MsgVote, 49, types.Hash{0x94})
	n.haltFileSays("OWN EXECUTION DIFFERS")
	n.haltFileSays("OWN DOUBLE SIGNATURE")
	n.chain.executed = true
	n.withoutHaltFile()
	n.s.checkUndecidedCommit(new(undecidedCommitWatch), time.Now())
	if !n.s.SafetyHalted() {
		t.Fatal("not halted")
	}
	n.haltFileSays("OWN DOUBLE SIGNATURE")
	n.mustBeHalted(100)
}

// BenchmarkSignatureGate is the look before a signature.
func BenchmarkSignatureGate(b *testing.B) {
	e := &ConsensusEngine{}
	var held atomic.Pointer[executionNote]
	e.execution = executionGate{chain: &executionProducer{}, held: func() bool { return held.Load() != nil }}
	for range b.N {
		if e.executionWithholdsLocked() {
			b.Fatal("withheld")
		}
	}
}

func TestOwnExecutionNoteIsDamaged(t *testing.T) {
	s, _, _ := executionService(t)
	rsUpdate(t, s.db, func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, ownExecutionKey, []byte("{")) })
	if err := s.restoreExecutionNote(s.engine.dataDir); err == nil {
		t.Fatal("a damaged note is taken")
	}
}

// A commit at or below the last placed one is not asked about. One above it is, also when a
// higher one is known.
func TestOnlyCommitsAboveThePlacedOneAreAsked(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	n.mustStart(nil)
	hash := func(v ViewNumber) types.Hash { return types.Hash{0x77, byte(v)} }
	note := func(views ...ViewNumber) {
		for _, v := range views {
			n.e.noteUnplacedCommit(&QuorumCertificate{View: v, BlockHash: hash(v)})
		}
	}
	asked := func(want ...ViewNumber) {
		t.Helper()
		n.e.dropPlacedCommits()
		var got []ViewNumber
		for _, c := range n.e.unplacedCommits {
			got = append(got, c.view)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("asked about %d, want %d", got, want)
		}
	}
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	note(70, 60, 80)
	n.e.roundState.setLastCommittedQC(&QuorumCertificate{View: 80, BlockHash: hash(80)})
	asked(70, 60, 80)
	n.e.importedBlocks[hash(70)] = true
	asked(80)
	note(65, 70, 75)
	asked(80, 75)
	n.e.importedBlocks[hash(90)] = true
	note(90)
	asked()
}

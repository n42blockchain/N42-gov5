// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A member without a vote record whose process stops between two writes.

package hotstuff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// stoppingDB commits writes as long as *left counts down, then none: the
// process stopped there.
type stoppingDB struct {
	kv.RwDB
	left *int
}

var errStopped = errors.New("stopped")

func (d stoppingDB) Update(ctx context.Context, f func(kv.RwTx) error) error {
	if *d.left == 0 {
		return errStopped
	}
	*d.left--
	return d.RwDB.Update(ctx, f)
}

// opNode is one profile-1 member over its stores; path "" means no separate
// vote store.
type opNode struct {
	t     *testing.T
	setup *testSetup
	db    kv.RwDB
	path  string
	s     *Service
	e     *ConsensusEngine
	out   chan EngineOutput
	left  int // writes before the process stops, negative for no stop
	// replayHead is --consensus.first-start-head of the next start.
	replayHead *NamedHead
	dir        string // the data directory, which the halt file is in
	asked      bool   // the engine asked for what arrived before an end
	chain      *executionProducer
}

func newOpNode(t *testing.T, separate bool) *opNode {
	n := &opNode{t: t, setup: newTestSetup(t, 4), db: memdb.NewTestDB(t), left: -1, dir: t.TempDir()}
	n.setup.engines = []int{1}
	if separate {
		n.path = filepath.Join(t.TempDir(), "votes")
	}
	return n
}

// start starts the member as Service.Start does up to the vote journal. The
// writes of openVoteStore count too.
func (n *opNode) start(floor *uint64) error {
	n.t.Helper()
	n.stop()
	n.e, n.out, n.s = feMember(n.t, n.setup, 1, stoppingDB{n.db, &n.left}, floor, FloorEntryOff)
	if n.replayHead != nil {
		if err := n.s.SetFirstStartHead(*n.replayHead); err != nil {
			n.t.Fatal(err)
		}
	}
	n.s.engine.dataDir = n.dir
	n.s.restoreSafetyHalt(n.dir)
	if n.chain != nil {
		n.s.blockProducer = n.chain
		if err := n.s.restoreExecutionNote(n.dir); err != nil {
			return err
		}
		n.s.guardExecution(n.e)
	}
	n.e.setSafetyHalted(n.s.SafetyHalted)
	if err := n.s.checkReplayRecord(false); err != nil {
		return err
	}
	if n.path != "" {
		if err := n.s.ConfigureVoteStore(n.path, types.Hash{42}, true); err != nil {
			n.t.Fatal(err)
		}
		if err := n.s.openVoteStore(); err != nil {
			return err
		}
		n.s.voteDB = stoppingDB{n.s.voteDB, &n.left}
	}
	if err := n.s.recoverState(); err != nil {
		return err
	}
	if err := n.s.seedVoteStore(); err != nil {
		return err
	}
	n.e.SetVoteJournal(n.s)
	n.asked = false
	n.e.setAbstentionGate(func() { n.asked = true })
	n.s.watchOwnMessages(n.e)
	n.e.waitAfterOwnHalt()
	return nil
}

// answer answers the engine's question before an end: nothing had arrived.
func (n *opNode) answer() {
	if n.asked {
		n.asked = false
		n.e.answerAbstentionGate(true, 0)
	}
}

func (n *opNode) stop() {
	if n.s != nil {
		n.s.cancel()
		n.s.closeVoteStore()
		n.s = nil
	}
}

func (n *opNode) mustStart(floor *uint64) {
	n.t.Helper()
	n.left = -1
	if err := n.start(floor); err != nil {
		n.t.Fatal(err)
	}
}

func opFloor(f uint64) *uint64 { return &f }

// storedState is the consensus record of db, nil for none.
func storedState(t *testing.T, db kv.RwDB) (st *ConsensusState) {
	t.Helper()
	if err := db.View(context.Background(), func(tx kv.Tx) (err error) {
		st, err = LoadConsensusState(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

// signs reports whether the member signs its Timeout now.
func (n *opNode) signs() bool {
	n.t.Helper()
	drainOutputs(n.out)
	if err := timeoutNow(n.e); err != nil {
		n.t.Fatal(err)
	}
	return countOutputs(drainOutputs(n.out), OutputBroadcast, MsgTimeout) > 0
}

// With a separate vote store the end of an abstention is in chaindata first. A
// stop on either side of the second write leaves an ended abstention, and
// nothing is signed before both are done.
func TestAbstentionEndReachesChaindataFirst(t *testing.T) {
	for stop, ended := range map[int]bool{0: false, 1: true, 2: true} {
		n := newOpNode(t, true)
		n.mustStart(nil)
		if floor, set, err := n.e.SetViewReportFloor(11, 0); err != nil || !set || floor < 12 {
			t.Fatalf("floor %d set %v err %v", floor, set, err)
		}
		view := n.e.collected() + 1
		qc := p1CommitQC(t, n.setup, p1TestIdentity, view, types.Hash{0x33})
		if err := p1Deliver(n.e, MsgDecide, &Decide{View: view, BlockHash: qc.BlockHash, CommitQC: qc}); err != nil {
			t.Fatal(err)
		}
		p1Event(t, n.e, EventBlockImported, types.Hash{0x32}, types.Hash{}) // the parent
		n.left = stop
		_ = n.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: qc.BlockHash, ParentHash: types.Hash{0x32}})
		n.answer()
		if _, pending := n.e.VoteFloor(); pending != (stop < 2) {
			t.Fatalf("stop after %d writes: pending %v", stop, pending)
		}
		if st := am43Load(t, n.s); st.VoteFloorPending == ended {
			t.Fatalf("stop after %d writes: chaindata has pending %v", stop, st.VoteFloorPending)
		}
		n.left = 0
		if _, err := n.e.signLockedForTest(); stop < 2 && err == nil {
			t.Fatalf("stop after %d writes: signed before the end was written", stop)
		}
		n.mustStart(nil)
		floor, pending := n.e.VoteFloor()
		if pending == ended || ended && (floor < view || n.e.LockedQC().View != view) {
			t.Fatalf("stop after %d writes, restart: floor %d pending %v lock %d", stop, floor, pending, n.e.LockedQC().View)
		}
		n.stop()
	}
}

// One of the two writes of the end fails and the member goes on: it still
// abstains and signs nothing. If chaindata has the end already, this process signs
// nothing any more, and the next start has the end in both stores; if not, the next
// event ends the abstention.
func TestAbstentionEndHalfWritten(t *testing.T) {
	for _, chaindata := range []bool{true, false} { // which write fails
		n := newOpNode(t, true)
		n.mustStart(nil)
		if _, set, err := n.e.SetViewReportFloor(11, 0); err != nil || !set {
			t.Fatalf("set %v err %v", set, err)
		}
		view := n.e.collected() + 1
		qc := p1CommitQC(t, n.setup, p1TestIdentity, view, types.Hash{0x33})
		if err := p1Deliver(n.e, MsgDecide, &Decide{View: view, BlockHash: qc.BlockHash, CommitQC: qc}); err != nil {
			t.Fatal(err)
		}
		p1Event(t, n.e, EventBlockImported, types.Hash{0x32}, types.Hash{}) // the parent
		none := 0
		main, votes := n.s.db, n.s.voteDB
		if chaindata {
			n.s.db = stoppingDB{main, &none}
		} else {
			n.s.voteDB = stoppingDB{votes, &none}
		}
		_ = n.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: qc.BlockHash, ParentHash: types.Hash{0x32}})
		n.answer()
		if _, pending := n.e.VoteFloor(); !pending || chaindata && n.signs() {
			t.Fatalf("chaindata fails=%v: pending %v, or signed", chaindata, pending)
		}
		if st := loadState(t, votes); !st.VoteFloorPending {
			t.Fatalf("chaindata fails=%v: the vote store has the end", chaindata)
		}
		if st := loadState(t, main); st.VoteFloorPending != chaindata {
			t.Fatalf("chaindata fails=%v: chaindata has pending %v", chaindata, st.VoteFloorPending)
		}
		n.s.db, n.s.voteDB = main, votes
		if chaindata {
			p1Event(t, n.e, EventBlockImported, types.Hash{0x34}, types.Hash{})
			n.answer()
			if _, pending := n.e.VoteFloor(); pending || loadState(t, votes).VoteFloorPending || loadState(t, main).VoteFloorPending {
				t.Fatal("the next event did not end the abstention in both stores")
			}
			n.stop()
			continue
		}
		// The stores work again. The process hears an own message and loses a message: it
		// signs nothing, and nothing of that is written.
		n.hears(MsgVote, view-1, types.Hash{0x90})
		n.e.dropFloor(true)
		if _, _, err := n.e.SetViewReportFloor(60, 60); err == nil {
			t.Fatal("a floor is collected")
		}
		if _, err := n.e.signLockedForTest(); !errors.Is(err, errEndHalfWritten) || !n.s.haltDropsOutput(EngineOutput{Type: OutputBroadcast}) || n.s.ctx.Err() == nil {
			t.Fatalf("%v, want the process stopped", err)
		}
		if st := loadState(t, votes); !st.VoteFloorPending || n.note() != nil {
			t.Fatalf("vote store pending %v, note %+v", st.VoteFloorPending, n.note())
		}
		n.mustStart(nil)
		n.mustSign("the next start")
		if loadState(t, n.s.voteDB).VoteFloorPending || loadState(t, n.db).VoteFloorPending || n.e.LockedQC().View != view {
			t.Fatalf("not ended in both stores, lock %d", n.e.LockedQC().View)
		}
		n.stop()
	}
}

// follow gives the member the TC of view, which it follows without signing.
func (n *opNode) follow(view ViewNumber) {
	n.t.Helper()
	tc := p1TC(n.t, n.setup, view, GenesisQC())
	if err := n.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, CertView: view, TC: &tc}); err != nil {
		n.t.Fatal(err)
	}
}

// commit gives the member the commit of view with its block, on a block that it
// has.
func (n *opNode) commit(view ViewNumber) {
	n.t.Helper()
	p1Event(n.t, n.e, EventBlockImported, types.Hash{0x32}, types.Hash{})
	commitTo(n.t, n.setup, n.e, view, types.Hash{0x33, byte(view)}, types.Hash{0x32})
	n.answer()
}

// A start with a floor above 0 and no complete record, stopped after each of
// its writes: the member never signs, and the next start, plain or with the
// same floor, abstains. Once the floor is on disk both know it.
func TestGivenFloorStartStoppedBetweenWrites(t *testing.T) {
	const F = 20
	for _, separate := range []bool{false, true} {
		for _, abstained := range []bool{false, true} { // an earlier start without a floor
			for _, again := range []*uint64{nil, opFloor(F)} {
				t.Run(fmt.Sprintf("separate=%v/abstained=%v/again=%v", separate, abstained, again != nil), func(t *testing.T) {
					for stop := 0; ; stop++ {
						n := newOpNode(t, separate)
						if abstained {
							n.mustStart(nil)
							n.follow(9)
						}
						n.left = stop
						err := n.start(opFloor(F))
						if err != nil && !errors.Is(err, errStopped) {
							t.Fatalf("stop after %d writes: %v", stop, err)
						}
						done := err == nil
						n.stop()
						st := storedState(t, n.db)
						marked := st != nil && st.VoteFloorGiven
						if done && (!marked || st.LeastVoteFloor != F || !st.VoteFloorPending) {
							t.Fatalf("started without the floor on disk: %+v", st)
						}

						n.mustStart(again)
						if _, pending := n.e.VoteFloor(); !pending || n.signs() {
							t.Fatalf("stop after %d writes: does not abstain", stop)
						}
						if n.e.floorGiven != (marked || again != nil) {
							t.Fatalf("stop after %d writes: given %v, on disk %v", stop, n.e.floorGiven, marked)
						}
						if n.e.floorGiven {
							n.commit(F)
							if _, pending := n.e.VoteFloor(); !pending {
								t.Fatal("ended by a commit at the floor")
							}
							n.commit(F + 1)
							if floor, pending := n.e.VoteFloor(); pending || floor < F || n.e.LockedQC().View != F+1 {
								t.Fatalf("floor %d pending %v lock %d after the commit", floor, pending, n.e.LockedQC().View)
							}
							n.mustStart(nil)
							if floor, pending := n.e.VoteFloor(); pending || floor < F || n.e.LockedQC().View != F+1 {
								t.Fatalf("restart after the end: floor %d pending %v lock %d", floor, pending, n.e.LockedQC().View)
							}
							if !n.signs() {
								t.Fatal("signs nothing after the end")
							}
						}
						n.stop()
						if done {
							if stop == 0 {
								t.Fatal("no write counted")
							}
							return
						}
					}
				})
			}
		}
	}
}

// A given floor stays valid while the member follows the others without
// signing. A higher one is a new statement and is checked against what the disk
// shows; floor 0 contradicts the record.
func TestGivenFloorAfterFollowing(t *testing.T) {
	for _, separate := range []bool{false, true} {
		n := newOpNode(t, separate)
		n.mustStart(opFloor(20))
		n.follow(39)
		view := n.e.CurrentView()
		if view <= 39 {
			t.Fatalf("view %d after TC(39)", view)
		}
		for _, c := range []struct {
			floor *uint64
			least ViewNumber
			err   string
		}{
			{nil, 20, ""}, {opFloor(20), 20, ""}, {opFloor(7), 20, ""},
			{opFloor(0), 20, "holds the floor 20"}, {opFloor(21), 20, "can enter view"},
			{opFloor(uint64(view) + 5), view + 5, ""},
		} {
			n.left = -1
			before := floorRaw(t, n.db)
			err := n.start(c.floor)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("floor %d: %v, want %q", *c.floor, err, c.err)
				}
				if !bytes.Equal(before, floorRaw(t, n.db)) {
					t.Fatalf("the refused floor %d changed the record", *c.floor)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, pending := n.e.VoteFloor(); !pending || n.signs() {
				t.Fatal("does not abstain")
			}
			if st := loadState(t, n.db); st.LeastVoteFloor != c.least || !st.VoteFloorGiven {
				t.Fatalf("record: least floor %d given %v, want %d", st.LeastVoteFloor, st.VoteFloorGiven, c.least)
			}
		}
		n.stop()
	}
}

// Floor 0 is refused for an abstaining record that shows a signature, in view 1
// too, where no certificate leads.
func TestFloorZeroRefusedBesideASignature(t *testing.T) {
	for name, sign := range map[string]func(*ConsensusState){
		"vote": func(st *ConsensusState) { st.LastVotedView, st.LastVotedHash = 1, types.Hash{1} },
		"commit vote": func(st *ConsensusState) {
			st.LastCommitVotedView, st.LastCommitVotedHash = 1, types.Hash{1}
			st.LockedQC = p1VoteQC(t, newTestSetup(t, 4), p1TestIdentity, 1, types.Hash{1})
		},
		"timeout": func(st *ConsensusState) { st.HighestTimeoutView = 1 },
		"block":   func(st *ConsensusState) { st.SealReservedView, st.SealReservedHash = 1, types.Hash{1} },
	} {
		n := newOpNode(t, false)
		st := &ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloorPending: true}
		sign(st)
		saveState(t, n.db, st)
		if err := n.start(opFloor(0)); err == nil || !strings.Contains(err.Error(), "or a signature") {
			t.Errorf("%s: %v, want refused", name, err)
		}
		n.stop()
	}
}

// The higher of a given and a collected floor counts, in either order.
func TestGivenAndCollectedFloor(t *testing.T) {
	for _, c := range []struct{ given, collected, want ViewNumber }{{20, 30, 30}, {30, 20, 30}} {
		n := newOpNode(t, false)
		n.mustStart(opFloor(uint64(c.given)))
		if _, set, err := n.e.SetViewReportFloor(0, c.collected); err != nil || !set {
			t.Fatalf("set %v err %v", set, err)
		}
		n.commit(c.want)
		if _, pending := n.e.VoteFloor(); !pending {
			t.Fatalf("given %d collected %d: ended by a commit at %d", c.given, c.collected, c.want)
		}
		n.commit(c.want + 1)
		if _, pending := n.e.VoteFloor(); pending {
			t.Fatalf("given %d collected %d: not ended by a commit above", c.given, c.collected)
		}
	}
}

// Off profile 1 a floor above 0 ends the abstention at the start as before.
func TestGivenFloorOffProfile1(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	for _, floor := range []*uint64{nil, opFloor(20)} {
		s, e, _ := e7aService(t, setup, base)
		if floor != nil {
			if err := s.SetOperatorVoteFloor(*floor); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		if got, pending := e.VoteFloor(); pending != (floor == nil) || floor != nil && got != 20 {
			t.Fatalf("floor %d pending %v", got, pending)
		}
	}
	if st := am43Load(t, base); st.VoteFloor != 20 || st.VoteFloorPending || st.VoteFloorGiven {
		t.Fatalf("record: floor %d pending %v given %v", st.VoteFloor, st.VoteFloorPending, st.VoteFloorGiven)
	}
}

// The commit that ends an abstention can be known as the lock only, because its output
// was dropped, and its block by the notice that it is on the own chain. Or, after a view
// entry that failed late, as the committed QC only, above the lock. The end locks on it,
// in memory and in the record.
func TestAbstentionEndLocksOnItsCommit(t *testing.T) {
	block := types.Hash{23}
	for name, take := range map[string]func(*opNode, *QuorumCertificate){
		"lock only": func(n *opNode, qc *QuorumCertificate) {
			n.e.mu.Lock()
			out := n.e.outputCh
			n.e.outputCh = make(chan EngineOutput) // full
			n.e.mu.Unlock()
			if err := n.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCCommit, CertView: qc.View, QC: qc}); err != nil {
				t.Fatal(err)
			}
			n.e.mu.Lock()
			n.e.outputCh = out
			n.e.mu.Unlock()
			if n.e.LockedQC().View != qc.View || n.e.LastCommittedQC().View != 0 {
				t.Fatalf("lock of view %d, commit of view %d", n.e.LockedQC().View, n.e.LastCommittedQC().View)
			}
		},
		"commit only": func(n *opNode, qc *QuorumCertificate) {
			n.e.mu.Lock()
			n.e.roundState.setLastCommittedQC(qc)
			n.e.mu.Unlock()
		},
	} {
		n := newOpNode(t, false)
		n.mustStart(opFloor(20))
		n.follow(30) // a certificate from below its view raises the lock only
		qc := p1CommitQC(t, n.setup, p1TestIdentity, 23, block)
		take(n, &qc)
		if st := loadState(t, n.db); st.LockedQC.View != 0 {
			t.Fatalf("%s: the record is locked on view %d before the block is here", name, st.LockedQC.View)
		}
		n.e.NoteCommittedOnOwnChain(block)
		n.answer()
		if _, pending := n.e.VoteFloor(); pending || n.e.LockedQC().View != 23 {
			t.Fatalf("%s: pending %v, lock of view %d", name, pending, n.e.LockedQC().View)
		}
		if st := loadState(t, n.db); st.VoteFloorPending || st.LockedQC.View != 23 || st.LockedQC.BlockHash != block {
			t.Fatalf("%s: the record: pending %v, locked on view %d", name, st.VoteFloorPending, st.LockedQC.View)
		}
		n.stop()
	}
}

// The height and parent of a block that was only fetched for the walk below the
// committed head do not end an abstention: the block has to be here.
func TestHeaderLinkEndsNoAbstention(t *testing.T) {
	n, block := newOpNode(t, false), types.Hash{23}
	n.mustStart(opFloor(20))
	qc := p1CommitQC(t, n.setup, p1TestIdentity, 23, block)
	n.e.mu.Lock()
	n.e.ch.links.known = map[types.Hash]headerLink{block: {num: 5, parent: types.Hash{22}}}
	n.e.mu.Unlock()
	if err := n.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCCommit, CertView: 23, QC: &qc}); err != nil {
		t.Fatal(err)
	}
	n.answer()
	n.mustAbstain("with the link of the block only")
	p1Executed(t, n.e, block, types.Hash{22})
	n.answer()
	if _, pending := n.e.VoteFloor(); pending {
		t.Fatal("goes on abstaining with the block")
	}
	n.stop()
}

// A link that the walk below the committed head asked for does not answer the question
// before the end.
func TestHeaderLinkDoesNotAnswerTheGate(t *testing.T) {
	n, parent := newOpNode(t, false), types.Hash{}
	var third *block.Header
	for num := uint64(0); num <= 5; num++ {
		parent = csHeader(t, n.db, num, parent, ViewNumber(num), nil)
		if num == 3 {
			rsUpdate(t, n.db, func(tx kv.RwTx) error { third = rawdb.ReadHeader(tx, parent, num); return nil })
		}
	}
	rsUpdate(t, n.db, func(tx kv.RwTx) error {
		rawdb.DeleteHeaderNumber(tx, third.Hash()) // lost, its canonical row is there
		return rawdb.WriteHotStuffCommittedHead(tx, parent)
	})
	n.mustStart(opFloor(20))
	n.e.SetCommittedChain(NewDBCommittedChain(context.Background(), n.db))
	p1Event(t, n.e, EventBlockImported, types.Hash{0x32}, types.Hash{})
	commitTo(t, n.setup, n.e, 22, types.Hash{0x33}, types.Hash{0x32})
	if !n.asked {
		t.Fatal("the end is not asked for")
	}
	qc := p1CommitQC(t, n.setup, p1TestIdentity, 3, third.Hash())
	if err := n.e.TakeCommitQC(&qc, "test"); err != nil {
		t.Fatal(err)
	}
	n.s.NotifyCommittedHeader(third)
	if _, ok := n.e.ch.links.known[third.Hash()]; !ok {
		t.Fatal("the link is not taken")
	}
	n.mustAbstain("with a link while the question is open")
	n.answer()
	if _, pending := n.e.VoteFloor(); pending {
		t.Fatal("the answer does not end the abstention")
	}
	n.stop()
}

// A fork found but not proven yet, and a halt of the service, hold the end too, also
// when they come after the question.
func TestForkOrHaltHoldsTheEnd(t *testing.T) {
	for _, fork := range []bool{true, false} {
		for _, asked := range []bool{false, true} {
			n, halted := newOpNode(t, false), false
			n.mustStart(opFloor(20))
			n.e.setSafetyHalted(func() bool { return halted })
			find := func() {
				if fork {
					n.e.ch.forked = types.Hash{0xF0}
				} else {
					halted = true
				}
			}
			if !asked {
				find()
			}
			p1Event(t, n.e, EventBlockImported, types.Hash{0x32}, types.Hash{})
			commitTo(t, n.setup, n.e, 22, types.Hash{0x33}, types.Hash{0x32})
			if n.asked != asked {
				t.Fatalf("fork %v: the end is asked for: %v, want %v", fork, n.asked, asked)
			}
			find()
			n.answer()
			n.mustAbstain("with a fork or a halt")
			if st := storedState(t, n.db); st == nil || !st.VoteFloorPending {
				t.Fatalf("fork %v: the end is in the record", fork)
			}
			n.stop()
		}
	}
}

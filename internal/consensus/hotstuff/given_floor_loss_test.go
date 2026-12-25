// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A message that names the member's own key is lost unchecked while it abstains with a
// floor from the operator.

package hotstuff

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// barred gives a member the floor 20 and loses a message; at view 9 it has seen
// the others go on.
func barred(t *testing.T, separate bool) *opNode {
	t.Helper()
	n := newOpNode(t, separate)
	n.mustStart(opFloor(20))
	n.follow(9)
	if !n.e.dropFloor(true) {
		t.Fatal("the loss counts for nothing")
	}
	n.commit(21)
	n.mustAbstain("a commit above the floor from before the loss")
	n.mustBeBarred(20)
	return n
}

func (n *opNode) mustBeBarred(least ViewNumber) {
	n.t.Helper()
	stores := []kv.RwDB{n.db}
	if n.s.voteDB != nil {
		stores = append(stores, n.s.voteDB)
	}
	for i, db := range stores {
		if st := loadState(n.t, db); !st.VoteFloorPending || !st.VoteFloorBarred || st.VoteFloorGiven || st.LeastVoteFloor != least {
			n.t.Fatalf("store %d: pending %v barred %v given %v least %d", i, st.VoteFloorPending, st.VoteFloorBarred, st.VoteFloorGiven, st.LeastVoteFloor)
		}
	}
}

// After the loss a start without the flag stays barred. One way out is a round of
// view reports begun later.
func TestLossBarsAGivenFloor(t *testing.T) {
	for _, separate := range []bool{false, true} {
		n := barred(t, separate)
		n.mustStart(nil)
		n.mustBeBarred(20)
		n.commit(22)
		n.mustAbstain("after a restart without the flag")
		from, needed := n.e.beginReportRound()
		if !needed {
			t.Fatal("no round")
		}
		if _, set, err := n.e.setRoundFloor(from, 0, 30, nil); err != nil || !set {
			t.Fatalf("set %v err %v", set, err)
		}
		n.comesBack(30)
	}
}

// The other way out is a start with a floor worked out anew: the same one or a
// higher one, never a lower one.
func TestFloorGivenAnewAfterALoss(t *testing.T) {
	for _, separate := range []bool{false, true} {
		for _, floor := range []uint64{20, 35} {
			t.Run(fmt.Sprintf("separate=%v/%d", separate, floor), func(t *testing.T) {
				n := newOpNode(t, separate)
				n.mustStart(opFloor(20))
				n.follow(9)
				n.e.dropFloor(true)
				for _, low := range []uint64{0, 1, 19} {
					before := floorRaw(t, n.db)
					if err := n.start(opFloor(low)); err == nil || !strings.Contains(err.Error(), "holds the floor 20") {
						t.Fatalf("floor %d: %v, want refused", low, err)
					}
					if !bytes.Equal(before, floorRaw(t, n.db)) {
						t.Fatalf("the refused floor %d changed the record", low)
					}
				}
				n.mustStart(opFloor(floor))
				n.mustStart(nil) // the record has it now
				if st := loadState(t, n.db); !st.VoteFloorGiven || st.VoteFloorBarred || st.LeastVoteFloor != ViewNumber(floor) {
					t.Fatalf("given %v barred %v least %d", st.VoteFloorGiven, st.VoteFloorBarred, st.LeastVoteFloor)
				}
				n.comesBack(ViewNumber(floor))
			})
		}
	}
}

// The same floor again is a new statement after a loss: what the member followed
// since is checked against it.
func TestSameFloorAfterALossIsCheckedAnew(t *testing.T) {
	n := newOpNode(t, false)
	n.mustStart(opFloor(20))
	n.follow(39)
	n.mustStart(opFloor(20))
	n.e.dropFloor(true)
	if err := n.start(opFloor(20)); err == nil || !strings.Contains(err.Error(), "can enter view") {
		t.Fatalf("%v, want refused", err)
	}
	n.stop()
}

// A start with the new floor that stops between its writes stays barred or has
// the new floor.
func TestFloorGivenAnewStoppedBetweenWrites(t *testing.T) {
	for _, separate := range []bool{false, true} {
		for stop := 0; ; stop++ {
			n := newOpNode(t, separate)
			n.mustStart(opFloor(20))
			n.e.dropFloor(true)
			n.left = stop
			done := n.start(opFloor(35)) == nil
			n.mustStart(nil)
			switch st := loadState(t, n.db); {
			case st.VoteFloorBarred && !st.VoteFloorGiven && !done:
				n.commit(36)
				n.mustAbstain(fmt.Sprintf("stop after %d writes", stop))
			case st.VoteFloorGiven && !st.VoteFloorBarred && st.LeastVoteFloor == 35:
				n.comesBack(35)
			default:
				t.Fatalf("stop after %d writes: given %v barred %v least %d", stop, st.VoteFloorGiven, st.VoteFloorBarred, st.LeastVoteFloor)
			}
			n.stop()
			if done {
				if stop == 0 {
					t.Fatal("no write counted")
				}
				break
			}
		}
	}
}

// A loss counts at once although the record cannot be written, and the timer writes
// it, with a separate vote store also if chaindata has it already.
func TestBarIsWrittenLater(t *testing.T) {
	for _, c := range []struct {
		separate bool
		writes   int
	}{{false, 0}, {true, 0}, {true, 1}} {
		n := newOpNode(t, c.separate)
		n.mustStart(opFloor(20))
		n.left = c.writes
		n.e.dropFloor(true)
		n.left = -1
		if st := loadState(t, n.db); st.VoteFloorBarred != (c.writes > 0) || n.e.hasFloorLocked() {
			t.Fatalf("after %d writes: barred %v", c.writes, st.VoteFloorBarred)
		}
		if n.signs() {
			t.Fatal("signed")
		}
		n.mustBeBarred(20)
		n.commit(21)
		n.mustAbstain("a commit above the floor from before the loss")
		n.stop()
	}
}

// Without a floor an own message from before the record gives none; it raises the least
// one only.
func TestOwnMessageGivesNoFloor(t *testing.T) {
	for _, typ := range []ConsensusMsgType{MsgVote, MsgCommitVote, MsgProposal, MsgTimeout, MsgNewView} {
		n := newOpNode(t, false)
		n.mustStart(nil)
		n.hears(typ, 26, types.Hash{0x26})
		if st := loadState(t, n.db); st.VoteFloorGiven || st.VoteFloorBarred || st.LeastVoteFloor != 26 || !n.note().Early || n.note().First {
			t.Fatalf("%v: given %v barred %v least %d, note %v", typ, st.VoteFloorGiven, st.VoteFloorBarred, st.LeastVoteFloor, n.note())
		}
		n.commit(27)
		n.mustAbstain("no floor but the own message")
		n.stop()
	}
}

// The only validator of a chain with a lost record is refused, not left to wait for a
// commit that nobody else can make. Its first start is as before, and so is a floor on
// its complete record.
func TestOnlyValidatorWithoutARecord(t *testing.T) {
	setup := newTestSetup(t, 1)
	start := func(db kv.RwDB, floor *uint64) (*ConsensusEngine, error) {
		e, _, s := feMember(t, setup, 0, db, floor, FloorEntryOff)
		return e, s.recoverState()
	}
	refused := func(what string, db kv.RwDB, floor *uint64) {
		t.Helper()
		before := rsTable(t, db)
		if _, err := start(db, floor); err == nil || !strings.Contains(err.Error(), "only validator") {
			t.Fatalf("%s: %v, want refused", what, err)
		}
		if !bytes.Equal(before, rsTable(t, db)) {
			t.Fatalf("%s: the refused start wrote", what)
		}
	}
	db := memdb.NewTestDB(t)
	refused("a floor on an empty directory", db, opFloor(20))
	lines := testlog.Lines(t, onlyValidatorWaits, func() {
		for range 2 {
			if e, err := start(db, nil); err != nil {
				t.Fatal(err)
			} else if _, pending := e.VoteFloor(); !pending {
				t.Fatal("a plain first start signs")
			}
		}
	})
	if len(lines) != 2 || !strings.Contains(lines[0], "--consensus.vote-floor 0") {
		t.Fatalf("lines %q, want one at each start that names the flag", lines)
	}
	refused("a floor on an abstaining record", db, opFloor(20))
	if e, err := start(db, opFloor(0)); err != nil {
		t.Fatal(err)
	} else if _, pending := e.VoteFloor(); pending {
		t.Fatal("floor 0 at the first start abstains")
	}
	for _, floor := range []*uint64{nil, opFloor(20)} {
		if e, err := start(db, floor); err != nil {
			t.Fatal(err)
		} else if _, pending := e.VoteFloor(); pending {
			t.Fatal("abstains on its own record")
		}
	}

	db = memdb.NewTestDB(t)
	storeHeader(t, &Service{db: db}, 1, 16, 1)
	refused("a block and no floor", db, nil)
	refused("a block and a floor above it", db, opFloor(17))
	db = memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return SaveConsensusState(tx, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := start(db, nil); err == nil || !strings.Contains(err.Error(), "only validator") {
		t.Fatalf("a record without a signature: %v, want refused", err)
	}
}

// The only validator is stopped after its first start with floor 0 and before its first
// signature, also after it has moved: the mark of that start makes the next one ordinary.
// A record that has moved without the mark is refused. Through Service.Start.
func TestOnlyValidatorStoppedBeforeItsFirstSignature(t *testing.T) {
	setup := newTestSetup(t, 1)
	service := func(db kv.RwDB, floor *uint64) *Service {
		h := p1StartHotStuff(t, setup, false)
		h.SetDataDir(t.TempDir())
		h.SetCommittedChain(NewDBCommittedChain(context.Background(), db))
		if err := h.EnableH2V4(csStartIdentity); err != nil {
			t.Fatal(err)
		}
		p0, _ := hsTMocknetPair(t)
		s := NewService(h, p0, db, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc")
		s.SetH2V4Identity(csStartIdentity)
		if err := s.ConfigureVoteStore(filepath.Join(t.TempDir(), "votes"), p1StartGenesis, false); err != nil {
			t.Fatal(err)
		}
		if floor != nil {
			if err := s.SetOperatorVoteFloor(*floor); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(s.cancel)
		return s
	}
	for _, moved := range []bool{false, true} {
		for _, mark := range []bool{true, false} {
			db := memdb.NewTestDB(t)
			first := service(db, new(uint64))
			if err := first.recoverState(); err != nil { // Start stopped before its goroutines
				t.Fatal(err)
			}
			st := loadState(t, db)
			if !st.VoteFloorZero || st.VoteFloorPending || st.showsSignature() {
				t.Fatalf("the first start wrote %+v", st)
			}
			if moved {
				st.View = 9
			}
			if !mark { // a write into the same record would keep it
				st.VoteFloorZero, db = false, memdb.NewTestDB(t)
			}
			saveState(t, db, st)
			s := service(db, nil)
			err := s.Start()
			if moved && !mark {
				if err == nil || !strings.Contains(err.Error(), "only validator") {
					t.Fatalf("moved without the mark: %v, want refused", err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("moved %v, mark %v: %v", moved, mark, err)
			}
			if err := timeoutNow(s.engine.Engine()); err != nil || !loadState(t, db).showsSignature() {
				t.Fatalf("moved %v, mark %v: %v, or nothing is signed", moved, mark, err)
			}
			s.Stop()
		}
	}
}

// Every refusal of a floor for a lost record says how one is worked out.
func TestRefusedFloorSaysHowOneIsWorkedOut(t *testing.T) {
	n := newOpNode(t, false)
	defer n.stop()
	refused := func(floor uint64, why string) {
		t.Helper()
		if err := n.start(&floor); err == nil || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), "at least 2f+1 OTHER members") ||
			!strings.Contains(err.Error(), "highest single value of all that were read") {
			t.Fatalf("floor %d: %v, want refused with %q", floor, err, why)
		}
	}
	n.mustStart(nil)
	n.follow(19)
	refused(5, "can enter view")
	n.mustStart(opFloor(30))
	refused(0, "vote-floor 0 refused")
	n.mustStart(nil)
	n.e.dropFloor(true)
	refused(29, "holds the floor 30")
	storeHeader(t, &Service{db: n.db}, 1, 40, 1)
	refused(35, "blocks up to view 40")
}

// refusesAnyFloor expects that no floor in the command takes the place of an own message.
func (n *opNode) refusesAnyFloor(view ViewNumber) {
	n.t.Helper()
	for _, floor := range []uint64{0, 1, uint64(view), uint64(view) + 1, uint64(view) + 1000} {
		before := floorRaw(n.t, n.db)
		if err := n.start(&floor); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("an own message of view %d", view)) || !strings.Contains(err.Error(), "Start without the flag") {
			n.t.Fatalf("floor %d: %v, want refused", floor, err)
		}
		if !bytes.Equal(before, floorRaw(n.t, n.db)) {
			n.t.Fatalf("the refused floor %d changed the record", floor)
		}
	}
}

// A member that waits above an own message, also when it lost one since: a floor from its
// operator is refused. After the loss only one from the reports of the others lifts the bar.
func TestGivenFloorAfterAnOwnMessageAndALoss(t *testing.T) {
	const V = 90
	for name, wait := range map[string]func(*opNode){
		"signing":     func(n *opNode) {},
		"given floor": func(n *opNode) { n.stop(); *n = *newOpNode(n.t, n.path != ""); n.mustStart(opFloor(20)) },
		"collected floor": func(n *opNode) {
			n.stop()
			*n = *newOpNode(n.t, n.path != "")
			n.mustStart(nil)
			if _, set, err := n.e.SetViewReportFloor(20, 0); err != nil || !set {
				n.t.Fatalf("set %v err %v", set, err)
			}
		},
	} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", name, separate), func(t *testing.T) {
				n := ownRecordNode(t, separate)
				wait(n)
				defer n.stop()
				n.hears(MsgVote, V, types.Hash{0x90})
				n.refusesAnyFloor(V)
				n.mustStart(nil)
				if !n.e.dropFloor(true) && name != "collected floor" { // the restart dropped that one
					t.Fatal("the loss cost nothing")
				}
				n.refusesAnyFloor(V)
				n.mustStart(nil)
				n.commit(V + 1)
				n.mustAbstain("a message was lost")
				if _, set, err := n.e.SetViewReportFloor(20, 0); err != nil || !set {
					t.Fatalf("set %v err %v", set, err)
				}
				n.comesBack(n.e.collected())
			})
		}
	}
}

// The same when the message was that of a second signer and the member is halted.
func TestGivenFloorAtAHaltedMemberAndALoss(t *testing.T) {
	const V, W = 90, 200
	for _, separate := range []bool{false, true} {
		n := ownRecordNode(t, separate)
		n.hears(MsgVote, V, types.Hash{0x90})
		n.commit(V + 1)
		n.mustSign("came back")
		n.hears(MsgVote, W, types.Hash{0x20})
		n.refusesAnyFloor(W)
		n.mustStart(nil)
		if !n.s.SafetyHalted() || !n.e.dropFloor(true) {
			t.Fatalf("halted %v, or the loss cost nothing", n.s.SafetyHalted())
		}
		n.withoutHaltFile()
		n.commit(W + 1)
		n.mustAbstain("a message was lost")
		if _, set, err := n.e.SetViewReportFloor(20, 0); err != nil || !set {
			t.Fatalf("set %v err %v", set, err)
		}
		n.comesBack(n.e.collected())
		n.stop()
	}
}

// A floor below the least one of the record is refused, whatever it comes from, and one at
// the view of an own message too. The refusal leaves the record as it is.
func TestFloorBelowTheLeastOne(t *testing.T) {
	lost := func(t *testing.T, separate bool, floor *uint64) *opNode {
		n := newOpNode(t, separate)
		n.mustStart(floor)
		return n
	}
	for name, c := range map[string]struct {
		member func(*testing.T, bool) *opNode
		least  uint64
	}{
		"an own message before any floor": {func(t *testing.T, separate bool) *opNode {
			n := lost(t, separate, nil)
			n.hears(MsgVote, 26, types.Hash{0x26})
			return n
		}, 27},
		"a collected floor": {func(t *testing.T, separate bool) *opNode {
			n := lost(t, separate, nil)
			if _, set, err := n.e.SetViewReportFloor(20, 0); err != nil || !set || n.e.collected() != 24 {
				t.Fatalf("set %v err %v floor %d", set, err, n.e.collected())
			}
			return n
		}, 24},
	} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", name, separate), func(t *testing.T) {
				n := c.member(t, separate)
				defer func() { n.stop() }()
				n.mustStart(nil)
				for _, low := range []uint64{1, c.least - 5, c.least - 1} {
					before := floorRaw(t, n.db)
					if err := n.start(opFloor(low)); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("never below %d", c.least)) {
						t.Fatalf("floor %d: %v, want refused", low, err)
					}
					if !bytes.Equal(before, floorRaw(t, n.db)) {
						t.Fatalf("the refused floor %d changed the record", low)
					}
				}
				n.mustStart(opFloor(c.least))
				n.mustStart(opFloor(c.least)) // it is given now
				n.comesBack(ViewNumber(c.least))
			})
		}
	}
}

// An own message was heard before there was any floor: one above it counts until a message
// was lost, whether or not one more is heard then.
func TestGivenFloorAfterAnEarlyOwnMessageAndALoss(t *testing.T) {
	const V = 26
	for _, separate := range []bool{false, true} {
		for _, again := range []bool{false, true} {
			n := newOpNode(t, separate)
			n.mustStart(nil)
			n.hears(MsgVote, V, types.Hash{0x26})
			n.e.dropFloor(true)
			above := ViewNumber(V)
			if again {
				above++
				n.hears(MsgVote, above, types.Hash{0x27})
			}
			n.refusesAnyFloor(above)
			n.mustStart(nil)
			if _, set, err := n.e.SetViewReportFloor(20, 0); err != nil || !set {
				t.Fatalf("set %v err %v", set, err)
			}
			n.comesBack(max(above, n.e.collected()))
			n.stop()
		}
	}
}

// The bar is one bit beside the abstention, which the pin's decoder reads as
// before. The merge keeps it from either side, over the mark of a given floor.
func TestBarredFloorRecord(t *testing.T) {
	st := givenRecord(5, 25, true)
	st.VoteFloorBarred = true
	raw := journalRaw(t, st)
	if got := journalDecode(t, raw); !got.VoteFloorPending || !got.VoteFloorBarred || got.VoteFloorGiven || got.LeastVoteFloor != 25 {
		t.Fatalf("decoded %+v", got)
	}
	if pin, err := pinDecodeConsensusStateV2(raw); err != nil || !pin.VoteFloorPending || pin.VoteFloor != 0 {
		t.Fatalf("pin decoder: %+v, %v", pin, err)
	}
	ended := &ConsensusState{View: 30, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: 31, VoteFloorBarred: true}
	if journalDecode(t, journalRaw(t, ended)).VoteFloorBarred {
		t.Fatal("the bar is written after the end")
	}
	for _, pair := range [][2]*ConsensusState{{st, givenRecord(6, 32, true)}, {givenRecord(6, 32, true), st}} {
		if m, err := mergeConsensusStates(pair[0], pair[1]); err != nil || !m.VoteFloorBarred || m.VoteFloorGiven || m.LeastVoteFloor != 32 {
			t.Fatalf("merged %+v, %v", m, err)
		}
	}
	if m, err := mergeConsensusStates(st, ended); err != nil || m.VoteFloorPending || m.VoteFloorBarred {
		t.Fatalf("merged %+v, %v", m, err)
	}
}

// The same through the service's road for a lost message, with its gate.
func TestLossWithAGivenFloorAndTheGate(t *testing.T) {
	r := newArrivedRig(t)
	r.e.mu.Lock()
	r.e.collectedFloor, r.e.roundBegun = 0, false // no reports in this run
	r.e.mu.Unlock()
	r.e.SetOperatorVoteFloor(r.floor)
	r.n.s.lostUnchecked(r.e, "b", true)
	r.commit(r.floor + 1)
	r.staysSilent("the floor from before the loss")
	r.collects(r.floor + 10)
	r.commit(r.floor + 40)
	r.ends()
}

// Only the start that makes a floor count again after a loss says so.
func TestWarnOfALiftedBar(t *testing.T) {
	for _, separate := range []bool{false, true} {
		n := newOpNode(t, separate)
		start := func(what string, floor *uint64, want int) {
			t.Helper()
			lines := testlog.Lines(t, "the floor before it did not count any more", func() { _ = n.start(floor) })
			if len(lines) != want {
				t.Errorf("separate=%v, %s: %d lines, want %d", separate, what, len(lines), want)
			}
		}
		start("first start", opFloor(20), 0)
		start("the same floor again", opFloor(20), 0)
		start("a higher floor", opFloor(22), 0)
		if !n.e.dropFloor(true) {
			t.Fatal("the loss counts for nothing")
		}
		start("no floor after the loss", nil, 0)
		start("a lower floor after the loss", opFloor(21), 0)
		start("the same floor after the loss", opFloor(22), 1)
		start("once more", opFloor(22), 0)
		n.stop()
	}
}

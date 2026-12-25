// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A record with a floor in force that does not say that a lock came with it.

package hotstuff

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

// Beside a head above genesis, and without a signature, such a record counts as lost.
func TestFloorWithoutALockCountsAsLost(t *testing.T) {
	const F = 24
	for name, record := range map[string]func(*opNode){
		"the record has moved": func(n *opNode) {
			st := loadState(t, n.db)
			st.VoteFloorPending, st.VoteFloor = false, F
			n.setRecord(st)
		},
		"only the blocks are there": func(n *opNode) {
			n.setRecord(&ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: F})
		},
	} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", name, separate), func(t *testing.T) {
				n := newOpNode(t, separate)
				head := rsOutput(t, n.setup, n.db)[rsHead]
				record(n)
				if err := n.startFrom(opFloor(F), head); !errors.Is(err, ErrReplayStart) {
					t.Fatalf("with the head of a replay: %v, want refused", err)
				}
				for range 2 {
					n.mustStart(nil)
					n.mustAbstain("plain start")
					if st := storedState(t, n.db); st.VoteFloor != 0 || st.LeastVoteFloor != F {
						t.Fatalf("floor %d, least floor %d, want 0 and %d", st.VoteFloor, st.LeastVoteFloor, F)
					}
				}
				if err := n.start(opFloor(0)); err == nil || !strings.Contains(err.Error(), "vote-floor 0 refused") {
					t.Fatalf("floor 0: %v, want refused", err)
				}
				n.mustStart(opFloor(F))
				n.mustAbstain("with the floor given again")
				n.comesBack(F)
			})
		}
	}
}

// The mark of the abstention and the vote store are two writes. A stop between them
// leaves a member that abstains.
func TestFloorWithoutALockStoppedBetweenWrites(t *testing.T) {
	const F = 24
	for left := 0; ; left++ {
		n := newOpNode(t, true)
		if err := n.startFrom(opFloor(F), rsOutput(t, n.setup, n.db)[rsHead]); err != nil {
			t.Fatal(err)
		}
		n.stop()
		st := loadState(t, n.db)
		st.VoteFloorLocked = false
		n.setRecord(st)
		n.left = left
		err := n.start(nil)
		n.left = -1
		n.mustStart(nil)
		n.mustAbstain(fmt.Sprintf("stopped after %d writes", left))
		n.mustStart(opFloor(F))
		n.comesBack(F)
		if err == nil {
			if left < 2 {
				t.Fatalf("%d writes, want two at least", left)
			}
			return
		}
	}
}

// No member of this version counts as lost, whenever it stops, nor one of an older
// version that has signed.
func TestMemberIsNotTakenForLost(t *testing.T) {
	const F = 24
	for name, member := range map[string]func(*opNode){
		"started with floor 0": func(n *opNode) {
			n.mustStart(opFloor(0))
			n.commit(2)
			n.follow(5)
			n.s.persistState()
		},
		"ended its abstention by a commit above a given floor": func(n *opNode) {
			n.mustStart(opFloor(F))
			n.commit(F + 1)
		},
		"ended its abstention by a commit above a collected floor": func(n *opNode) {
			n.mustStart(nil)
			if _, set, err := n.e.SetViewReportFloor(0, F); err != nil || !set {
				t.Fatalf("set %v err %v", set, err)
			}
			n.commit(n.e.collected() + 1)
		},
		"started from the head of a replay": func(n *opNode) {
			if err := n.startFrom(opFloor(F), rsOutput(t, n.setup, n.db)[rsHead]); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", name, separate), func(t *testing.T) {
				n := newOpNode(t, separate)
				member(n)
				for i := range 3 {
					n.stop()
					st := storedState(t, n.db)
					if st.VoteFloorPending || st.showsSignature() || !st.leftGenesis() {
						t.Fatalf("start %d: record %+v", i, st)
					}
					n.mustStart(nil)
					if _, pending := n.e.VoteFloor(); pending {
						t.Fatalf("start %d: abstains", i)
					}
				}
				if !n.signs() {
					t.Fatal("signs nothing")
				}
				n.stop()
			})
		}
	}

	b := types.Hash{3}
	for name, st := range map[string]*ConsensusState{
		"signed above the floor": {View: 30, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: F, LastVotedView: 26, LastVotedHash: b},
		"a Timeout":              {View: 9, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: F, HighestTimeoutView: 8},
		"a floor at genesis":     {View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: F},
	} {
		n := newOpNode(t, false)
		saveState(t, n.db, st)
		n.mustStart(nil)
		if floor, pending := n.e.VoteFloor(); pending || floor != F {
			t.Errorf("%s: floor %d, abstains %v", name, floor, pending)
		}
		n.stop()
	}
}

// Off profile 1, and for a node that is no member, the record is left as it is.
func TestFloorWithoutALockElsewhere(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	record := &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: 24}
	saveState(t, base.db, record)
	s, e, _ := e7aService(t, setup, base)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if floor, pending := e.VoteFloor(); pending || floor != 24 {
		t.Fatalf("off profile 1: floor %d, abstains %v", floor, pending)
	}

	n := newOpNode(t, false)
	saveState(t, n.db, record)
	e, _, s = feMember(t, n.setup, 1, n.db, nil, FloorEntryOff)
	e.myIndex = NonMemberIndex
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if st := storedState(t, n.db); st.VoteFloorPending || st.VoteFloor != 24 {
		t.Fatalf("no member: floor %d, abstains %v", st.VoteFloor, st.VoteFloorPending)
	}
}

// The bit changes one byte of the record, and the decoder of the pin reads the rest as
// before. The bit stands beside a floor in force only.
func TestLockedFloorBit(t *testing.T) {
	setup := newTestSetup(t, 4)
	plain := downgradeState(t, setup)
	with := *plain
	with.VoteFloorLocked = true
	a, b := journalRaw(t, plain), journalRaw(t, &with)
	diff := 0
	for i := range a {
		if a[i] != b[i] {
			diff++
		}
	}
	if len(a) != len(b) || diff != 1 {
		t.Fatalf("%d and %d bytes, %d differ", len(a), len(b), diff)
	}
	if !journalDecode(t, b).VoteFloorLocked || journalDecode(t, a).VoteFloorLocked {
		t.Fatal("the bit does not come back")
	}
	pinA, errA := pinDecodeConsensusStateV2(a)
	pinB, errB := pinDecodeConsensusStateV2(b)
	if errA != nil || errB != nil || !reflect.DeepEqual(pinA, pinB) {
		t.Fatalf("the pin reads %+v (%v) and %+v (%v)", pinA, errA, pinB, errB)
	}
	for name, change := range map[string]func(*ConsensusState){
		"abstains": func(st *ConsensusState) { st.VoteFloor, st.VoteFloorPending = 0, true },
		"no floor": func(st *ConsensusState) { st.VoteFloor = 0 },
	} {
		st := with
		change(&st)
		if journalDecode(t, journalRaw(t, &st)).VoteFloorLocked {
			t.Errorf("%s: the bit is written", name)
		}
	}
}

// A vote store that is alone in saying so does not decide it.
func TestLockedFloorIsDecidedByChaindata(t *testing.T) {
	const F = 24
	n := newOpNode(t, true)
	n.mustStart(opFloor(F))
	n.commit(F + 1)
	n.stop()
	st := loadState(t, n.db)
	st.VoteFloorLocked = false
	rsUpdate(t, n.db, func(tx kv.RwTx) error { return writeConsensusState(tx, st) })
	n.mustStart(nil)
	n.mustAbstain("chaindata without the bit")
	n.stop()
}

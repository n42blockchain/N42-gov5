// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A member started with floor 0: its record says so from the first write on, so
// a restart before its first signature is an ordinary one.

package hotstuff

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
)

func zeroRecord(view ViewNumber, zero bool) *ConsensusState {
	return &ConsensusState{View: view, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloorZero: zero}
}

func TestFloorZeroRecord(t *testing.T) {
	plain, zero := journalRaw(t, zeroRecord(5, false)), journalRaw(t, zeroRecord(5, true))
	if len(plain) != len(zero) || !bytes.Equal(plain[:len(plain)-1], zero[:len(zero)-1]) || plain[len(plain)-1] != 0 || zero[len(zero)-1] != 4 {
		t.Fatalf("more than one bit differs:\n%x\n%x", plain, zero)
	}
	if st := journalDecode(t, zero); !st.VoteFloorZero || st.VoteFloorPending || st.VoteFloorGiven {
		t.Fatalf("decoded %+v", st)
	}
	if journalDecode(t, plain).VoteFloorZero {
		t.Fatal("read from a record without the bit")
	}
	if old, err := pinDecodeConsensusStateV2(zero); err != nil || old.VoteFloorPending || old.VoteFloor != 0 || old.View != 5 {
		t.Fatalf("a decoder without the bit: %+v, %v", old, err)
	}
	// Never beside the abstention, written or read.
	pending := givenRecord(5, 0, false)
	raw := journalRaw(t, pending)
	pending.VoteFloorZero = true
	if !bytes.Equal(raw, journalRaw(t, pending)) {
		t.Fatal("the bit is written for an abstaining member")
	}
	raw = bytes.Clone(raw)
	raw[len(raw)-1] |= voteFloorFlagZero
	if st := journalDecode(t, raw); !st.VoteFloorPending || st.VoteFloorZero {
		t.Fatalf("decoded %+v", st)
	}
}

func TestFloorZeroMerge(t *testing.T) {
	for _, c := range []struct {
		a, b *ConsensusState
		want bool
	}{
		{zeroRecord(5, true), zeroRecord(9, false), true},
		{zeroRecord(9, true), zeroRecord(5, false), true},
		{zeroRecord(5, false), zeroRecord(9, false), false},
		{zeroRecord(5, true), givenRecord(9, 0, false), false}, // it abstains
	} {
		for _, pair := range [][2]*ConsensusState{{c.a, c.b}, {c.b, c.a}} {
			if m, err := mergeConsensusStates(pair[0], pair[1]); err != nil || m.VoteFloorZero != c.want || m.VoteFloorPending && c.want {
				t.Errorf("%+v, %v, want the bit %v", m, err, c.want)
			}
		}
	}
}

// The member starts with floor 0, also after a start without a floor, follows
// commits and signs nothing. A plain restart finds a member as before. Without
// the bit the same record is refused.
func TestFloorZeroThenOnlyFollowing(t *testing.T) {
	for _, separate := range []bool{false, true} {
		for _, abstained := range []bool{false, true} {
			t.Run(fmt.Sprintf("separate=%v/abstained=%v", separate, abstained), func(t *testing.T) {
				following := func() (*opNode, *ConsensusState) {
					n := newOpNode(t, separate)
					if abstained {
						n.mustStart(nil)
					}
					n.mustStart(opFloor(0))
					n.commit(2)
					n.commit(3)
					n.s.persistState()
					if out := drainOutputs(n.out); countOutputs(out, OutputBroadcast, MsgTimeout) > 0 {
						t.Fatal("signed")
					}
					n.stop()
					return n, storedState(t, n.db)
				}
				n, st := following()
				if !st.VoteFloorZero || st.VoteFloorPending || st.LastCommittedQC.View != 3 {
					t.Fatalf("record %+v", st)
				}
				for range 2 {
					n.mustStart(nil)
					if floor, pending := n.e.VoteFloor(); floor != 0 || pending || n.e.LockedQC().View != 3 || n.e.CurrentView() != 4 {
						t.Fatalf("floor %d pending %v lock %d view %d", floor, pending, n.e.LockedQC().View, n.e.CurrentView())
					}
				}
				if !n.signs() {
					t.Fatal("signs nothing")
				}
				n.stop()

				// Chaindata without the bit: a vote store that has it does not count.
				n, st = following()
				if st.VoteFloorZero = false; !st.onlyReplayed() {
					t.Fatalf("the record shows a member without the bit already: %+v", st)
				}
				rsUpdate(t, n.db, func(tx kv.RwTx) error { return writeConsensusState(tx, st) })
				if err := n.start(nil); !errors.Is(err, ErrUnmarkedReplay) {
					t.Fatalf("%v, want ErrUnmarkedReplay", err)
				}
				n.stop()
			})
		}
	}
}

// A stop after each write of the start with floor 0: an ended abstention in
// chaindata always says what ended it.
func TestFloorZeroStartStoppedBetweenWrites(t *testing.T) {
	for _, separate := range []bool{false, true} {
		for _, abstained := range []bool{false, true} {
			for _, again := range []*uint64{nil, opFloor(0)} {
				t.Run(fmt.Sprintf("separate=%v/abstained=%v/again=%v", separate, abstained, again != nil), func(t *testing.T) {
					for stop := 0; ; stop++ {
						n := newOpNode(t, separate)
						if abstained {
							n.mustStart(nil)
						}
						n.left = stop
						err := n.start(opFloor(0))
						if err != nil && !errors.Is(err, errStopped) {
							t.Fatalf("stop after %d writes: %v", stop, err)
						}
						done := err == nil
						n.stop()
						st := storedState(t, n.db)
						ended := st != nil && !st.VoteFloorPending
						if ended != (st != nil && st.VoteFloorZero) || done && !ended {
							t.Fatalf("stop after %d writes: %+v", stop, st)
						}
						n.mustStart(again)
						if _, pending := n.e.VoteFloor(); pending != (!ended && again == nil) {
							t.Fatalf("stop after %d writes: pending %v", stop, pending)
						}
						n.stop()
						if st := storedState(t, n.db); st.VoteFloorZero == st.VoteFloorPending {
							t.Fatalf("stop after %d writes, restart: %+v", stop, st)
						}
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

// No other start writes the bit: neither a floor above 0, nor floor 0 for a
// member that has a record, nor a start off profile 1.
func TestFloorZeroBitOnlyFromAnAbstentionThatItEnds(t *testing.T) {
	n := newOpNode(t, false)
	n.mustStart(opFloor(20))
	n.commit(21)
	n.s.persistState()
	n.stop()
	if st := storedState(t, n.db); st.VoteFloorPending || st.VoteFloorZero {
		t.Fatalf("after a floor above 0: %+v", st)
	}
	n = newOpNode(t, false)
	st := zeroRecord(5, false)
	st.HighestTimeoutView = 4
	saveState(t, n.db, st)
	n.mustStart(opFloor(0))
	n.s.persistState()
	n.stop()
	if storedState(t, n.db).VoteFloorZero {
		t.Fatal("floor 0 for a member with a record")
	}
	setup := newTestSetup(t, 4)
	for _, abstained := range []bool{false, true} {
		base, _ := newTestServiceWithDB(t, setup)
		if abstained {
			saveState(t, base.db, givenRecord(1, 0, false))
		}
		s, e, _ := e7aService(t, setup, base)
		if err := s.SetOperatorVoteFloor(0); err != nil {
			t.Fatal(err)
		}
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		s.persistState()
		if _, pending := e.VoteFloor(); pending || storedState(t, base.db).VoteFloorZero {
			t.Fatalf("off profile 1: pending %v, record %+v", pending, storedState(t, base.db))
		}
	}
}

// The bit beside the mark of a replay is refused at every start, and the refused
// start writes nothing. Floor 0 itself is refused on the output of a replay.
func TestFloorZeroBesideAReplaysMark(t *testing.T) {
	for _, separate := range []bool{false, true} {
		n := newOpNode(t, separate)
		head := rsOutput(t, n.setup, n.db)[rsHead]
		before := rsTable(t, n.db)
		if err := n.start(opFloor(0)); err == nil || !bytes.Equal(before, rsTable(t, n.db)) {
			t.Fatalf("floor 0 on the output of a replay: %v", err)
		}
		st := loadState(t, n.db)
		st.VoteFloorPending, st.VoteFloorZero = false, true
		rsUpdate(t, n.db, func(tx kv.RwTx) error { return writeConsensusState(tx, st) })
		before = rsTable(t, n.db)
		for _, start := range []func() error{
			func() error { return n.start(nil) },
			func() error { return n.start(opFloor(24)) },
			func() error { return n.startFrom(opFloor(24), head) },
		} {
			if err := start(); !errors.Is(err, ErrReplayStart) || !bytes.Equal(before, rsTable(t, n.db)) {
				t.Fatalf("%v, want refused and nothing written", err)
			}
		}
		n.stop()
	}
}

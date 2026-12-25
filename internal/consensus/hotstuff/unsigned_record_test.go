// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A record that has moved but shows no signature of this member's key: the
// member abstains as after a lost record.

package hotstuff

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// unsignedMoves are the signs, each alone, that a record went on from the head
// of a replay.
var unsignedMoves = map[string]func(*testing.T, *testSetup, *ConsensusState){
	"later view": func(_ *testing.T, _ *testSetup, st *ConsensusState) { st.View = rsHead + 2 },
	"entry TC": func(t *testing.T, setup *testSetup, st *ConsensusState) {
		tc := p1TC(t, setup, rsHead+1, st.LockedQC)
		st.EntryTC = &tc
	},
	"lock above the commit": func(t *testing.T, setup *testSetup, st *ConsensusState) {
		st.LockedQC, st.View = p1VoteQC(t, setup, p1TestIdentity, rsHead+1, types.Hash{6}), rsHead+2
	},
}

// movedNode is a member whose record went on from a replay without a mark.
func movedNode(t *testing.T, separate bool, move func(*testing.T, *testSetup, *ConsensusState), change func(*ConsensusState)) *opNode {
	t.Helper()
	n := newOpNode(t, separate)
	rsOutput(t, n.setup, n.db)
	st := loadState(t, n.db)
	st.VoteFloorPending = false
	commit := p1CommitQC(t, n.setup, p1TestIdentity, rsHead, st.LastCommittedQC.BlockHash) // without the own key
	st.LockedQC, st.LastCommittedQC = commit, commit
	move(t, n.setup, st)
	if change != nil {
		change(st)
	}
	n.setRecord(st)
	return n
}

// setRecord replaces the record in chaindata and removes the mark of a replay.
func (n *opNode) setRecord(st *ConsensusState) {
	n.t.Helper()
	rsUpdate(n.t, n.db, func(tx kv.RwTx) error {
		if err := tx.Delete(modules.HotStuffState, replayHeadKey); err != nil {
			return err
		}
		return writeConsensusState(tx, st)
	})
}

func (n *opNode) mustAbstain(what string) {
	n.t.Helper()
	if _, pending := n.e.VoteFloor(); !pending || n.signs() || n.e.ProductionRefused(n.e.CurrentView()) == "" {
		n.t.Fatalf("%s: pending %v, or it signs", what, pending)
	}
	if st := storedState(n.t, n.db); !st.VoteFloorPending {
		n.t.Fatalf("%s: chaindata does not say that the member abstains", what)
	}
	if n.s.voteDB != nil && !loadState(n.t, n.s.voteDB).VoteFloorPending {
		n.t.Fatalf("%s: the vote store does not say that the member abstains", what)
	}
}

// comesBack ends the abstention by a commit above the highest floor, and by none
// at it.
func (n *opNode) comesBack(floor ViewNumber) {
	n.t.Helper()
	n.commit(floor)
	n.mustAbstain("after a commit at the floor")
	n.commit(floor + 1)
	if got, pending := n.e.VoteFloor(); pending || got < floor || n.e.LockedQC().View != floor+1 {
		n.t.Fatalf("commit above %d: floor %d pending %v lock %d", floor, got, pending, n.e.LockedQC().View)
	}
	n.mustStart(nil)
	if _, pending := n.e.VoteFloor(); pending || !n.signs() {
		n.t.Fatal("abstains again after the end")
	}
	n.stop()
}

func TestUnsignedRecordAbstains(t *testing.T) {
	const F = 24
	for name, move := range unsignedMoves {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", name, separate), func(t *testing.T) {
				n := movedNode(t, separate, move, nil)
				for range 2 {
					n.mustStart(nil)
					n.mustAbstain("plain start")
				}
				if err := n.start(opFloor(0)); err == nil || !strings.Contains(err.Error(), "vote-floor 0 refused") {
					t.Fatalf("floor 0: %v, want refused", err)
				}
				n.mustStart(opFloor(F))
				n.mustAbstain("with a floor")
				n.comesBack(F)

				n = movedNode(t, separate, move, nil)
				if err := n.start(opFloor(3)); err == nil || !strings.Contains(err.Error(), "vote-floor 3 refused") {
					t.Fatalf("floor below the stored view: %v, want refused", err)
				}
				n.mustStart(nil) // the reports of the others
				if _, set, err := n.e.SetViewReportFloor(0, F); err != nil || !set {
					t.Fatalf("set %v err %v", set, err)
				}
				n.comesBack(n.e.collected())

				n = movedNode(t, separate, move, nil)
				if err := n.startFrom(opFloor(F), n.headHash()); !errors.Is(err, ErrReplayStart) {
					t.Fatalf("start from the head of a replay: %v, want refused", err)
				}
				n.stop()
			})
		}
	}
}

// A later view alone counts too, with the lock still at genesis.
func TestUnsignedRecordAboveGenesis(t *testing.T) {
	n := newOpNode(t, false)
	saveState(t, n.db, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
	n.mustStart(nil)
	n.mustAbstain("view 9")
	n.stop()
}

func (n *opNode) headHash() types.Hash { return loadState(n.t, n.db).LastCommittedQC.BlockHash }

// A stop after each write of the first such start: the next start abstains.
func TestUnsignedRecordStartStoppedBetweenWrites(t *testing.T) {
	for _, floor := range []*uint64{nil, opFloor(24)} {
		for stop := 0; ; stop++ {
			n := movedNode(t, true, unsignedMoves["later view"], nil)
			n.left = stop
			err := n.start(floor)
			if err != nil && !errors.Is(err, errStopped) {
				t.Fatalf("stop after %d writes: %v", stop, err)
			}
			n.mustStart(nil)
			n.mustAbstain(fmt.Sprintf("stop after %d writes", stop))
			n.stop()
			if err == nil {
				if stop == 0 {
					t.Fatal("no write counted")
				}
				break
			}
		}
	}
}

// One own signature, a floor that came with a lock, or the bit of floor 0 makes it a member's record,
// also when only the vote store has the signature.
func TestSignedRecordStartsAsBefore(t *testing.T) {
	b := types.Hash{3}
	for name, sign := range map[string]func(*ConsensusState){
		"vote":        func(st *ConsensusState) { st.LastVotedView, st.LastVotedHash = 3, b },
		"commit vote": func(st *ConsensusState) { st.LastCommitVotedView, st.LastCommitVotedHash = 3, b },
		"timeout":     func(st *ConsensusState) { st.HighestTimeoutView = 3 },
		"block":       func(st *ConsensusState) { st.SealReservedView, st.SealReservedHash = 3, b },
		"floor":       func(st *ConsensusState) { st.VoteFloor, st.VoteFloorLocked = 3, true },
		"floor 0":     func(st *ConsensusState) { st.VoteFloorZero = true },
	} {
		for move, f := range unsignedMoves {
			n := movedNode(t, false, f, sign)
			n.mustStart(nil)
			if _, pending := n.e.VoteFloor(); pending || !n.signs() {
				t.Errorf("%s/%s: abstains", name, move)
			}
			n.stop()
		}
	}

	n := movedNode(t, true, unsignedMoves["later view"], func(st *ConsensusState) { st.HighestTimeoutView = 3 })
	n.mustStart(nil)
	n.stop()
	st := loadState(t, n.db)
	st.HighestTimeoutView = 0
	n.setRecord(st)
	n.mustStart(nil)
	if _, pending := n.e.VoteFloor(); pending {
		t.Error("the Timeout in the vote store does not count")
	}
	n.stop()

	// A record that has not left genesis.
	n = newOpNode(t, false)
	saveState(t, n.db, &ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
	n.mustStart(nil)
	if _, pending := n.e.VoteFloor(); pending {
		t.Error("abstains at genesis")
	}
	n.stop()
}

// A node without a key in the set is no member: its record stays as it is. With
// the key it abstains.
func TestUnsignedRecordOfAFollower(t *testing.T) {
	n := movedNode(t, false, unsignedMoves["later view"], nil)
	for _, member := range []bool{false, true} {
		e, _, s := feMember(t, n.setup, 1, n.db, nil, FloorEntryOff)
		if !member {
			e.myIndex = NonMemberIndex
		}
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		if st := storedState(t, n.db); st.VoteFloorPending != member {
			t.Fatalf("member %v: the record says abstaining %v", member, st.VoteFloorPending)
		}
	}
}

func TestUnsignedRecordOffProfile1(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	saveState(t, base.db, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
	s, e, _ := e7aService(t, setup, base)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if _, pending := e.VoteFloor(); pending || storedState(t, base.db).VoteFloorPending {
		t.Fatal("abstains off profile 1")
	}
}

// A member of a running chain that an earlier version started with floor 0, so
// without the bit, and that has only followed: it abstains once and comes back by
// the reports of the others or by a floor of the operator.
func TestMemberThatOnlyFollowed(t *testing.T) {
	const F = 24
	for _, separate := range []bool{false, true} {
		for _, given := range []bool{false, true} {
			t.Run(fmt.Sprintf("separate=%v/given=%v", separate, given), func(t *testing.T) {
				n := newOpNode(t, separate)
				n.mustStart(opFloor(0))
				n.commit(2)
				n.commit(3)
				n.follow(5)
				n.s.persistState()
				n.stop()
				st := storedState(t, n.db)
				if st.showsSignature() || st.View <= 4 {
					t.Fatalf("record %+v", st)
				}
				n.mustStart(nil) // with the bit it goes on
				if _, pending := n.e.VoteFloor(); pending {
					t.Fatal("abstains in spite of the bit")
				}
				n.stop()
				st.VoteFloorZero = false
				n.setRecord(st)

				n.mustStart(nil)
				n.mustAbstain("plain start")
				floor := ViewNumber(F)
				if given {
					n.mustStart(opFloor(F))
					n.mustAbstain("with a floor")
				} else {
					if _, set, err := n.e.SetViewReportFloor(0, F); err != nil || !set {
						t.Fatalf("set %v err %v", set, err)
					}
					floor = n.e.collected()
				}
				n.comesBack(floor)
			})
		}
	}
}

// Seven members start together, from the head of a replay or from genesis with
// floor 0. A TC moves all of them, three sign a Timeout after it, and all stop.
// The four others, more than f, show no signature. All restart without a flag, none abstains,
// and the chain goes on.
func TestFleetRestartsBeforeItsFirstSignatures(t *testing.T) {
	const n, F, signed = 7, 24, 3
	for _, replayed := range []bool{true, false} {
		t.Run(fmt.Sprintf("replayed=%v", replayed), func(t *testing.T) {
			f := newFEFleet(t, n)
			floor, tcView, high := uint64(0), ViewNumber(1), GenesisQC()
			for i := range f.dbs {
				var head types.Hash
				if replayed {
					floor, tcView = F, rsHead+3
					hashes := rsOutput(t, f.setup, f.dbs[i])
					head, high = hashes[rsHead], loadState(t, f.dbs[i]).LockedQC
					for k := 1; k <= rsHead; k++ {
						f.parent[hashes[k]], f.view[hashes[k]] = hashes[k-1], ViewNumber(k)
					}
				}
				e, out, s := feMember(t, f.setup, i, f.dbs[i], &floor, FloorEntryOff)
				if replayed {
					if err := s.SetFirstStartHead(NamedHead{Number: rsHead, Hash: head}); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.recoverState(); err != nil {
					t.Fatal(err)
				}
				e.SetVoteJournal(s)
				f.engines[i], f.chans[i], f.svcs[i] = e, out, s
			}
			for i, e := range f.engines {
				q := p1QC(t, f.setup.keys, f.setup.vs, tcView, types.Hash{}, H2V4TimeoutSigningMessage(p1TestIdentity, tcView), 0, 1, 2, 3, 4)
				tc := TimeoutCertificate{View: tcView, AggregateSignature: q.AggregateSignature, Signers: q.Signers, HighQC: high}
				if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, CertView: tcView, TC: &tc}); err != nil {
					t.Fatal(err)
				}
				if i < signed {
					if err := timeoutNow(e); err != nil {
						t.Fatal(err)
					}
				}
				f.svcs[i].cancel()
				st := loadState(t, f.dbs[i])
				if st.showsSignature() != (i < signed) || st.View <= tcView {
					t.Fatalf("member %d: signature %v view %d", i, st.showsSignature(), st.View)
				}
			}
			for i := range f.engines {
				if err := f.start(i, nil, FloorEntryOff); err != nil {
					t.Fatal(err)
				}
				if _, pending := f.engines[i].VoteFloor(); pending {
					t.Fatalf("member %d abstains", i)
				}
			}
			if _, _, ok := f.feWalk(feAll(n), 0, ViewNumber(floor)+tcView+1, 60); !ok {
				t.Fatalf("no commit after the restart; views:%s", feViews(f))
			}
		})
	}
}

// The CommitQC of a block that is not here yet leads to the next view too, so a
// floor has to be at that view or above, also if nothing else in the record says so.
func TestFloorBesideAnUndecidedCommit(t *testing.T) {
	record := func(t *testing.T) *opNode {
		n := newOpNode(t, false)
		qc := p1CommitQC(t, n.setup, p1TestIdentity, 9, types.Hash{9})
		n.setRecord(&ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), UndecidedCommit: &qc})
		return n
	}
	for _, floor := range []uint64{0, 2, 9} {
		n := record(t)
		if err := n.start(opFloor(floor)); err == nil || !strings.Contains(err.Error(), "can enter view 10") {
			t.Errorf("floor %d: %v, want refused", floor, err)
		}
		n.stop()
	}
	n := record(t)
	n.mustStart(opFloor(10))
	n.mustAbstain("with a floor at the view after the commit")
	n.stop()
}

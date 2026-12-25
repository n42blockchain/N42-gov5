// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The floor of the operator for a member without a vote record (ruling 52 h):
// the record of it, the abstention under it, and its end.

package hotstuff

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func givenRecord(view, least ViewNumber, given bool) *ConsensusState {
	return &ConsensusState{View: view, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(),
		VoteFloorPending: true, LeastVoteFloor: least, VoteFloorGiven: given}
}

// The mark is one bit of the flags byte. The pin's decoder reads the abstention
// and ignores the bit; a record without the bit decodes as before.
func TestGivenFloorRecord(t *testing.T) {
	plain, given := journalRaw(t, givenRecord(5, 25, false)), journalRaw(t, givenRecord(5, 25, true))
	if st := journalDecode(t, given); !st.VoteFloorPending || !st.VoteFloorGiven || st.LeastVoteFloor != 25 || st.VoteFloor != 0 {
		t.Fatalf("decoded %+v", st)
	}
	if st := journalDecode(t, plain); !st.VoteFloorPending || st.VoteFloorGiven || st.LeastVoteFloor != 25 {
		t.Fatalf("decoded %+v", st)
	}
	diff := 0
	for i := range given {
		if given[i] != plain[i] {
			diff++
		}
	}
	if len(given) != len(plain) || diff != 1 {
		t.Fatalf("%d bytes differ, lengths %d and %d", diff, len(given), len(plain))
	}
	pin, err := pinDecodeConsensusStateV2(given)
	if err != nil || !pin.VoteFloorPending || pin.VoteFloor != 0 || pin.View != 5 {
		t.Fatalf("pin decoder: %+v, %v", pin, err)
	}
	// Without a floor, or after the end, the bit is not written.
	for _, st := range []*ConsensusState{givenRecord(5, 0, true),
		{View: 5, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: 25, VoteFloorGiven: true}} {
		clean := *st
		clean.VoteFloorGiven = false
		if !bytes.Equal(journalRaw(t, st), journalRaw(t, &clean)) {
			t.Fatalf("the bit is written for %+v", st)
		}
	}
	// A damaged record with the bit and no floor was given none.
	raw := bytes.Clone(journalRaw(t, givenRecord(5, 0, false)))
	raw[len(raw)-1] |= voteFloorFlagGiven
	if st := journalDecode(t, raw); !st.VoteFloorPending || st.VoteFloorGiven {
		t.Fatalf("decoded %+v", st)
	}
}

// The merge keeps the mark, from either side, while the merged record
// abstains, with the higher floor. It is gone with the abstention.
func TestGivenFloorMerge(t *testing.T) {
	ended := &ConsensusState{View: 30, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: 31}
	for _, c := range []struct {
		a, b           *ConsensusState
		pending, given bool
		least          ViewNumber
	}{
		{givenRecord(5, 25, true), givenRecord(6, 32, false), true, true, 32},
		{givenRecord(5, 25, true), givenRecord(6, 0, false), true, true, 25},
		{givenRecord(5, 25, true), givenRecord(6, 40, true), true, true, 40},
		{givenRecord(5, 25, false), givenRecord(6, 0, false), true, false, 25},
		{givenRecord(5, 25, true), ended, false, false, 25},
	} {
		for _, pair := range [][2]*ConsensusState{{c.a, c.b}, {c.b, c.a}} {
			m, err := mergeConsensusStates(pair[0], pair[1])
			if err != nil {
				t.Fatal(err)
			}
			if m.VoteFloorPending != c.pending || m.VoteFloorGiven != c.given || m.LeastVoteFloor != c.least {
				t.Errorf("pending %v given %v least %d, want %v %v %d", m.VoteFloorPending, m.VoteFloorGiven, m.LeastVoteFloor, c.pending, c.given, c.least)
			}
		}
	}
}

// The mark reaches chaindata first. A vote store that has it beside chaindata
// that has not, or that shows an end chaindata does not know of, is an older
// one: the member abstains and nothing says that a floor was given.
func TestVoteStoreNeverGivesAFloor(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, c := range []struct {
		name        string
		main, store *ConsensusState
		given       bool
		least       ViewNumber
	}{
		{"in the store only", givenRecord(16, 0, false), givenRecord(1, 25, true), false, 25},
		{"in chaindata only", givenRecord(16, 25, true), givenRecord(1, 0, false), true, 25},
		{"in both", givenRecord(16, 25, true), givenRecord(1, 25, true), true, 25},
		{"the store has an end", givenRecord(16, 25, true),
			&ConsensusState{View: 30, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: 31}, false, 31},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, old, db := filepath.Join(t.TempDir(), "votes"), memdb.NewTestDB(t), memdb.NewTestDB(t)
			restartSaveJournal(t, &Service{db: old}, c.store)
			s, _ := floorVoteStoreService(t, setup, old, path, -1)
			if err := s.seedVoteStore(); err != nil {
				t.Fatal(err)
			}
			if err := s.voteDB.Update(context.Background(), func(tx kv.RwTx) error { return writeConsensusState(tx, c.store) }); err != nil {
				t.Fatal(err)
			}
			s.cancel()
			s.closeVoteStore()
			restartSaveJournal(t, &Service{db: db}, c.main)
			for range 2 {
				s, _ = floorVoteStoreService(t, setup, db, path, -1)
				for _, st := range []*ConsensusState{am43Load(t, s), journalDecode(t, floorRaw(t, s.voteDB))} {
					if !st.VoteFloorPending || st.VoteFloorGiven && !c.given || st.LeastVoteFloor > c.least {
						t.Fatalf("pending %v given %v least %d", st.VoteFloorPending, st.VoteFloorGiven, st.LeastVoteFloor)
					}
				}
				if st := am43Load(t, s); st.VoteFloorGiven != c.given || st.LeastVoteFloor != c.least {
					t.Fatalf("chaindata: given %v least %d, want %v %d", st.VoteFloorGiven, st.LeastVoteFloor, c.given, c.least)
				}
				s.cancel()
				s.closeVoteStore()
			}
		})
	}
}

// One member of seven loses its record and gets a floor above the present view.
// The others go on without it; its first signature is in a view above the floor.
func TestGivenFloorInARunningFleet(t *testing.T) {
	const n, lost = 7, 3
	f, before := feWarm(t, n, func(ViewNumber) ([]*uint64, []FloorEntryMode) {
		return make([]*uint64, n), make([]FloorEntryMode, n)
	})
	F := before + 20
	f.dbs[lost] = memdb.NewTestDB(t)
	if err := f.start(lost, opFloor(uint64(F)), FloorEntryOff); err != nil {
		t.Fatal(err)
	}
	f.seen[lost], f.commits[lost] = map[types.Hash]bool{}, nil
	f.reimport(lost)
	f.resetSigned()
	if _, _, ok := f.feWalk(feAll(n), lost, F+20, 400); !ok {
		t.Fatalf("no commit above %d; views:%s", F, feViews(f))
	}
	if bad := f.signedBelow(lost, F+1); len(bad) > 0 {
		t.Fatalf("signed at or below the floor %d: %v", F, bad)
	}
	if _, pending := f.engines[lost].VoteFloor(); pending || len(f.signed[lost]) == 0 {
		t.Fatalf("still silent (pending %v) after commits above %d", pending, F)
	}
}

// On a chain without a block the committed head may be genesis. That does not
// end the abstention of a member with a given floor: above the floor it gives
// valid blocks on genesis no vote and proposes none, also after a restart.
func TestGivenFloorOnAnEmptyChain(t *testing.T) {
	const own = 1
	genesis := p1TestIdentity.GenesisHash
	for _, floor := range []uint64{0, 17} {
		for name, restart := range map[string][]*uint64{"first start": nil, "restart": {nil}, "restart with the floor": {&floor}} {
			t.Run(fmt.Sprintf("%d/%s", floor, name), func(t *testing.T) {
				// at returns the member in view, which TC(tcView) enters.
				at := func(tcView, view ViewNumber) (*lostNet, *ConsensusEngine, chan EngineOutput) {
					n, db := newLostNet(t), memdb.NewTestDB(t)
					if err := db.Update(context.Background(), func(tx kv.RwTx) error {
						rawdb.WriteHeaderNumber(tx, genesis, 0)
						rawdb.WriteHeadBlockHash(tx, genesis)
						return rawdb.WriteCanonicalHash(tx, genesis, 0)
					}); err != nil {
						t.Fatal(err)
					}
					for _, op := range append([]*uint64{&floor}, restart...) {
						if err := n.start(own, db, op); err != nil {
							t.Fatal(err)
						}
					}
					e, chain := n.engines[own], NewDBCommittedChain(context.Background(), db)
					e.SetCommittedChain(chain)
					if ok, err := chain.AtGenesis(); err != nil || !ok {
						t.Fatalf("at genesis %v, %v", ok, err)
					}
					tc := p1TC(t, n.setup, tcView, GenesisQC())
					if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, CertView: tcView, TC: &tc}); err != nil {
						t.Fatal(err)
					}
					if got := e.CurrentView(); got != view {
						t.Fatalf("view %d, want %d", got, view)
					}
					drainOutputs(n.outs[own])
					return n, e, n.outs[own]
				}
				want := 1
				if floor > 0 {
					want = 0
				}
				abstains := func(e *ConsensusEngine) {
					if _, pending := e.VoteFloor(); pending != (floor > 0) {
						t.Fatalf("abstains %v with floor %d", pending, floor)
					}
				}

				n, e, ch := at(16, 24)
				b := types.Hash{0xB0, 24}
				if err := p1Deliver(e, MsgProposal, p1Proposal(n.setup, p1TestIdentity, 24, b, GenesisQC(), 3)); err != nil {
					t.Fatal(err)
				}
				p1Executed(t, e, b, genesis)
				p1Event(t, e, EventBlockChecked, b, genesis)
				if got := p1Votes(ch, MsgVote); got != want {
					t.Fatalf("%d votes for a block on genesis, want %d", got, want)
				}
				if err := p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: 24, BlockHash: b, QC: p1VoteQC(t, n.setup, p1TestIdentity, 24, b)}); err != nil {
					t.Fatal(err)
				}
				if got := p1Votes(ch, MsgCommitVote); got != want {
					t.Fatalf("%d votes after its PrepareQC, want %d", got, want)
				}
				abstains(e)

				_, e, ch = at(32, 40) // a view that the member leads
				if !e.IsCurrentLeader() {
					t.Fatal("not the leader of view 40")
				}
				p := types.Hash{0xB0, 40}
				e.noteProfile1HeaderView(p, 40)
				p1Executed(t, e, p, genesis)
				drainOutputs(ch)
				if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: p}); err != nil {
					t.Fatal(err)
				}
				if got := am38RecertProposal(drainOutputs(ch)); (got != nil) != (want == 1) {
					t.Fatalf("own proposal %v, want %d", got, want)
				}
				if reason := e.ProductionRefused(41); (reason == "") != (want == 1) {
					t.Fatalf("production refused: %q", reason)
				}
				abstains(e)
			})
		}
	}
}

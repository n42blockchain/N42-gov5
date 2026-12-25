// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A chain at genesis needs no committed head for a vote. That ends no abstention: a
// member with a collected floor signs nothing for a block on genesis above the
// floor, also after a restart. Nor does one with a floor above 0 from the operator, whose
// record was lost. With floor 0 from the operator it signs all of it.
func TestGenesisEndsNoAbstention(t *testing.T) {
	for _, tc := range []struct {
		name               string
		abstains, restarts bool
		again              bool // collects a floor after the restart too
		floor              uint64
	}{
		{name: "floor 0"},
		{name: "floor 0, restarted", restarts: true},
		{name: "floor above 0", floor: 5},
		{name: "floor above 0, restarted", floor: 5, restarts: true},
		{name: "collected", abstains: true},
		{name: "collected, restarted", abstains: true, restarts: true},
		{name: "collected, restarted, collected again", abstains: true, restarts: true, again: true},
	} {
		t.Run(tc.name, func(t *testing.T) { genesisEndsNoAbstention(t, tc.abstains, tc.restarts, tc.again, tc.floor) })
	}
}

func genesisEndsNoAbstention(t *testing.T, abstains, restarts, again bool, floor uint64) {
	const self, view = 3, ViewNumber(11) // it leads the view, and member 0 the next
	setup, genesis := newTestSetup(t, 4), p1TestIdentity.GenesisHash
	setup.engines = []int{self}
	base, _ := newTestServiceWithDB(t, setup)
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeaderNumber(tx, genesis, 0)
		rawdb.WriteHeadBlockHash(tx, genesis)
		return rawdb.WriteCanonicalHash(tx, genesis, 0)
	}); err != nil {
		t.Fatal(err)
	}
	chain := NewDBCommittedChain(context.Background(), base.db)
	var (
		e   *ConsensusEngine
		out chan EngineOutput
	)
	start := func(first bool) {
		t.Helper()
		var s *Service
		s, e = v14P1Service(t, setup, base, newV14Net("p3"))
		out = make(chan EngineOutput, 256)
		e.mu.Lock()
		e.myIndex, e.secretKey, e.outputCh = self, setup.keys[self], out
		e.mu.Unlock()
		if first && !abstains {
			if err := s.SetOperatorVoteFloor(floor); err != nil {
				t.Fatal(err)
			}
		}
		e.SetCommittedChain(chain)
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		if at, err := chain.AtGenesis(); err != nil || !at {
			t.Fatalf("precondition: at genesis %v, err %v", at, err)
		}
	}
	state := func(what string) {
		t.Helper()
		// A given floor ends no abstention by itself either.
		if _, pending := e.VoteFloor(); pending != (abstains || floor > 0) {
			t.Fatalf("%s: abstains %v, want %v", what, pending, abstains || floor > 0)
		}
	}
	collect := func() {
		t.Helper()
		if floor, set, err := e.SetViewReportFloor(5, 0); err != nil || !set || floor == 0 || floor >= view {
			t.Fatalf("floor %d set %v err %v", floor, set, err)
		}
	}
	enter := func(v ViewNumber) {
		t.Helper()
		m, tc := signedTimeout(e, setup, v, 1, 1), p1TC(t, setup, v-1, GenesisQC())
		m.HighTC = &tc
		if err := am38Deliver(t, e, m); err != nil || e.CurrentView() != v {
			t.Fatalf("in view %d, want %d: %v", e.CurrentView(), v, err)
		}
		drainOutputs(out)
	}
	signed := func(kind ConsensusMsgType) {
		t.Helper()
		want, outs := 1, drainOutputs(out)
		if abstains || floor > 0 {
			want = 0
		}
		if n := countOutputs(outs, OutputSendToValidator, kind) + countOutputs(outs, OutputBroadcast, kind); n != want {
			t.Fatalf("%d messages of kind %v, want %d", n, kind, want)
		}
	}

	start(true)
	if abstains {
		collect()
	}
	state("before")
	if restarts {
		start(false)
		state("after the restart")
	}
	if again {
		collect()
	}

	enter(view)
	own := types.Hash{0xE1}
	e.noteProfile1HeaderView(own, view)
	p1Executed(t, e, own, genesis)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: own}); err != nil {
		t.Fatal(err)
	}
	signed(MsgProposal)

	enter(view + 1)
	b := types.Hash{0xE2}
	_ = p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, view+1, b, GenesisQC(), int(LeaderForView(view+1, setup.vs))))
	e.noteProfile1HeaderView(b, view+1)
	p1Executed(t, e, b, genesis)
	p1Event(t, e, EventBlockChecked, b, genesis)
	signed(MsgVote)
	_ = p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: view + 1, BlockHash: b, QC: p1VoteQC(t, setup, p1TestIdentity, view+1, b)})
	signed(MsgCommitVote)
	state("at the end")
}

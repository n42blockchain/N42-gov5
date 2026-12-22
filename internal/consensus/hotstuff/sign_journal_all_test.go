// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

type recordingVoteJournal struct {
	states []*ConsensusState
	err    error
}

func (j *recordingVoteJournal) JournalVote(st *ConsensusState) error {
	if j.err != nil {
		return j.err
	}
	j.states = append(j.states, st)
	return nil
}

// On a chain without n42Profile the entered view and the seal reservation are
// journalled when the switch is on, and neither is when it is off.
func TestSignJournalAllWithoutProfile1(t *testing.T) {
	block := types.Hash{0x0B}
	for _, on := range []bool{true, false} {
		restore := SetSignJournalAllForTest(on)
		setup := newTestSetup(t, 4)
		e, _ := newTestEngine(t, setup, 0)
		j := &recordingVoteJournal{}
		e.voteJournal = j
		if e.profile1() {
			t.Fatal("test setup: engine is on profile 1")
		}
		e.mu.Lock()
		err := e.advanceToView(5)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		entry := len(j.states)
		if r := e.ReserveSealedBlock(5, block); r != "" {
			t.Fatalf("on=%v: reservation refused: %q", on, r)
		}
		if on {
			if entry != 1 || j.states[0].View != 5 {
				t.Fatalf("view entry not journalled: %d records", entry)
			}
			if len(j.states) != 2 || j.states[1].SealReservedView != 5 || j.states[1].SealReservedHash != block {
				t.Fatalf("seal reservation not journalled: %d records", len(j.states))
			}
			if r := e.ProductionRefusedForBlock(5, types.Hash{0x0C}); r != "sealed_view_reserved" {
				t.Fatalf("a second block for the view: refusal %q", r)
			}
			j.err = errors.New("disk")
			if r := e.ReserveSealedBlock(6, block); r != "seal_reservation_failed" {
				t.Fatalf("failed journal write: refusal %q", r)
			}
		} else if len(j.states) != 0 {
			t.Fatalf("switch off: %d records", len(j.states))
		}
		restore()
	}
}

// A leader that also leads the next view builds that view's block right after
// its own proposal. Under the signing rule the header must name the next
// view: stamped with the current one, the seal gate refused every prebuilt
// block (already_voted_view) and each such view timed out.
func TestSignJournalAllPrebuiltBlockNamesTheNextView(t *testing.T) {
	defer SetSignJournalAllForTest(true)()
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.leaderTenure = 1_000_000_000
	v := e.CurrentView()
	if !e.IsCurrentLeader() || !e.LeadsView(v+1) {
		t.Fatal("test setup: want the leader of both views")
	}
	if got := e.BuildView(); got != v {
		t.Fatalf("before the proposal: BuildView = %d, want %d", got, v)
	}
	e.mu.Lock()
	err := e.journalPrepareVote(v, types.Hash{0x0B})
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if got := e.BuildView(); got != v+1 {
		t.Fatalf("after the proposal: BuildView = %d, want %d", got, v+1)
	}
	if r := e.ProductionRefusedForBlock(e.BuildView(), types.Hash{0x0C}); r != "" {
		t.Fatalf("prebuilt block refused at seal: %q", r)
	}
}

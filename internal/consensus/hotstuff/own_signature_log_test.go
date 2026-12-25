// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
)

const recordLine = "own signature test: record written"

// tellingJournal writes a line for each record.
type tellingJournal struct{ VoteJournal }

func (j tellingJournal) JournalVote(st *ConsensusState) error {
	err := j.VoteJournal.JournalVote(st)
	if err == nil {
		fmt.Fprintln(os.Stderr, recordLine)
	}
	return err
}

// ownSignatures runs fn and returns the lines for own signatures, each only if a record
// was written before it.
func ownSignatures(t *testing.T, fn func()) (got []string) {
	t.Helper()
	lines := testlog.Lines(t, "own signature", fn)
	for i, l := range lines {
		if l == recordLine {
			continue
		}
		_, msg, ok := strings.Cut(l, `msg="`)
		msg, rest, _ := strings.Cut(msg, `"`)
		var kind, block string
		var view uint64
		if _, err := fmt.Sscanf(msg, "own signature kind=%s view=%d block=%s", &kind, &view, &block); !ok || err != nil {
			t.Errorf("line %q: %v", l, err)
		}
		if !strings.Contains(rest, fmt.Sprintf(" view=%d", view)) {
			t.Errorf("no field view: %q", l)
		}
		if !slices.Contains(lines[:i], recordLine) {
			t.Errorf("no record before %q", msg)
		}
		got = append(got, msg)
	}
	return got
}

// Each kind of own signature gives one line of the same form, when its record is on disk.
// Without the record there is none, and a repeat gives none.
func TestOwnSignatureLines(t *testing.T) {
	for _, fails := range []bool{false, true} {
		journal := func(j VoteJournal) VoteJournal {
			if fails {
				return failingVoteJournal{}
			}
			return tellingJournal{j}
		}
		check := func(what string, got []string, want ...string) {
			t.Helper()
			if fails {
				want = nil
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s, journal fails %v:\n got %q\nwant %q", what, fails, got, want)
			}
		}
		setup := newTestSetup(t, 4)
		const view = 21
		b, parent := types.Hash{0xb1}, types.Hash{0xb0}
		lock := p1VoteQC(t, setup, p1TestIdentity, view-1, parent)
		member := func(idx ValidatorIndex) *ConsensusEngine {
			e, _ := am33bEngine(t, setup, int(idx), view, true)
			e.mu.Lock()
			e.roundState.lockedQC = lock
			e.mu.Unlock()
			signedUpTo(e, view-1)
			e.SetVoteJournal(journal(&recordingJournal{}))
			e.noteProfile1HeaderView(b, view)
			p1Event(t, e, EventBlockImported, parent, types.Hash{})
			p1Executed(t, e, b, parent)
			p1Event(t, e, EventBlockChecked, b, parent)
			return e
		}
		probe, _ := am33bEngine(t, setup, 0, view, true)
		leader := probe.LeaderForView(view, setup.vs)
		line := func(kind string, v ViewNumber, block string) string {
			return fmt.Sprintf("own signature kind=%s view=%d block=%s", kind, v, block)
		}

		e := member(leader)
		check("seal", ownSignatures(t, func() {
			for range 2 {
				_ = e.ReserveSealedBlock(view, b)
			}
		}), line("seal", view, b.Hex()))
		check("proposal", ownSignatures(t, func() { _ = e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: b}) }),
			line("proposal", view, b.Hex()), line("vote", view, b.Hex()))
		check("the leader's CommitVote", ownSignatures(t, func() {
			for i := range ValidatorIndex(4) {
				if i != leader {
					_ = p1Deliver(e, MsgVote, vtfVote(setup, e, view, i, b).Payload)
				}
			}
		}), line("commit_vote", view, b.Hex()))

		e = member((leader + 1) % 4)
		check("vote", ownSignatures(t, func() {
			_ = p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, view, b, lock, int(leader)))
		}), line("vote", view, b.Hex()))
		check("CommitVote", ownSignatures(t, func() {
			_ = p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: view, BlockHash: b, QC: p1VoteQC(t, setup, p1TestIdentity, view, b)})
		}), line("commit_vote", view, b.Hex()))
		check("Timeout", ownSignatures(t, func() {
			for range 2 {
				_ = timeoutNow(e)
			}
		}), line("timeout", view, "none"))

		var next ViewNumber
		e = member(func() ValidatorIndex {
			probe.mu.Lock()
			defer probe.mu.Unlock()
			next = probe.viewAfterTC(view)
			return probe.LeaderForView(next, setup.vs)
		}())
		check("the first NewView after a joined Timeout", ownSignatures(t, func() {
			for i := range 4 {
				if ValidatorIndex(i) != e.MyIndex() {
					_ = p1Deliver(e, MsgTimeout, signedTimeout(e, setup, view, i, i))
				}
			}
		}), line("timeout", view, "none"), line("new_view", next, "none"))
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile 1, AM38 item 9: the entered view is durable before the node acts
// in it.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// p1TestTC is a TC for view signed by validators 0, 1, 2 in the H2-v4
// timeout domain, with the genesis QC as high QC.
func p1TestTC(t *testing.T, setup *testSetup, view ViewNumber) *TimeoutCertificate {
	t.Helper()
	tc := NewTimeoutCollector(view, setup.vs.Len())
	msg := H2V4TimeoutSigningMessage(p1TestIdentity, view)
	for i := 0; i < setup.vs.QuorumSize(); i++ {
		if err := tc.AddVerifiedTimeout(ValidatorIndex(i), setup.keys[i].Sign(msg), GenesisQC()); err != nil {
			t.Fatalf("add timeout %d: %v", i, err)
		}
	}
	cert, err := tc.BuildTCWithMessages(setup.vs, msg, func(*QuorumCertificate) error { return nil })
	if err != nil {
		t.Fatalf("build TC: %v", err)
	}
	return cert
}

// am33bEngine is (profile-1) member idx at view atView with nothing timed out.
func am33bEngine(t *testing.T, setup *testSetup, idx int, atView ViewNumber, p1 bool) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	var e *ConsensusEngine
	var out chan EngineOutput
	if p1 {
		e, out = newP1Engine(t, setup, idx)
	} else {
		e, out = newTestEngine(t, setup, idx)
	}
	e.mu.Lock()
	err := e.advanceToView(atView)
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("advanceToView(%d): %v", atView, err)
	}
	drainOutputs(out)
	return e, out
}

// AM38 item 9: entering a view journals it; off profile 1 nothing changes.
func TestAM38i9ViewEntryJournalled(t *testing.T) {
	defer SetSignJournalAllForTest(false)() // the profile-1 gate alone
	setup := newTestSetup(t, 4)
	for _, p1 := range []bool{true, false} {
		var e *ConsensusEngine
		if p1 {
			e, _ = newP1Engine(t, setup, 0)
		} else {
			e, _ = newTestEngine(t, setup, 0)
		}
		j := &recordingJournal{}
		e.SetVoteJournal(j)
		e.mu.Lock()
		err := e.advanceToView(7)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if !p1 {
			if len(j.states) != 0 {
				t.Fatalf("non-profile-1 engine journalled %d states on view entry", len(j.states))
			}
			continue
		}
		if got := j.last(t).View; got != 7 {
			t.Fatalf("journalled view %d, want 7", got)
		}
		// Re-entering is a no-op; a higher view journals again.
		n := len(j.states)
		e.mu.Lock()
		e.journalViewEntry(7)
		_ = e.advanceToView(9)
		e.mu.Unlock()
		if len(j.states) != n+1 || j.last(t).View != 9 {
			t.Fatalf("journal after view 9: %d states, last view %d", len(j.states), j.last(t).View)
		}
	}
}

// AM38 item 9 through a TC: the journal holds the entered view before the
// OutputViewChanged that lets the node act in it is emitted.
func TestAM38i9TCEntryJournalledBeforeViewChanged(t *testing.T) {
	const v = 6
	setup := newTestSetup(t, 7)
	e, out := am33bEngine(t, setup, 0, v-1, true)
	j := &recordingJournal{}
	e.SetVoteJournal(j)
	tm := am38Timeout(setup, e, v, 2, GenesisQC())
	tm.HighTC = p1TestTC(t, setup, v-1)
	if err := am38Deliver(t, e, tm); err != nil {
		t.Fatal(err)
	}
	if len(j.states) == 0 || j.states[0].View != v {
		t.Fatalf("first journal entry %v, want view %d", j.states, v)
	}
	seen := false
	for _, o := range drainOutputs(out) {
		if o.Type == OutputViewChanged && o.View == v {
			seen = true
		}
	}
	if !seen {
		t.Fatal("no OutputViewChanged for the entered view")
	}
}

// A failed view-entry write does not stop the node; it is counted.
func TestAM38i9JournalFailureCounted(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	e.SetVoteJournal(failingVoteJournal{})
	before := metricViewEntryJournalFailed.Get()
	e.mu.Lock()
	err := e.advanceToView(4)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if e.CurrentView() != 4 {
		t.Fatalf("view %d, want 4", e.CurrentView())
	}
	if metricViewEntryJournalFailed.Get() != before+1 {
		t.Fatal("failed view-entry write not counted")
	}
}

// A leader whose entry into view v could not be journalled builds, seals,
// pushes and proposes nothing in v: a restart could restore below v and
// propose a second block there (E15). The next view, journalled, is normal.
func TestAM38i9JournalFailureRefusesProduction(t *testing.T) {
	const view ViewNumber = 5 // tenure 1, n = 4: the same leader again at 9
	setup := newTestSetup(t, 4)
	probe, _ := newP1Engine(t, setup, 0)
	e, out := newP1Engine(t, setup, int(probe.LeaderForView(view, setup.vs)))
	e.SetVoteJournal(failingVoteJournal{})
	e.mu.Lock()
	err := e.advanceToView(view)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	if r := e.ProductionRefused(view); r != "view_journal_failed" {
		t.Fatalf("ProductionRefused(%d) = %q, want view_journal_failed", view, r)
	}
	before := productionRefusedCount("view_journal_failed", "propose")
	own := types.Hash{0xD5}
	e.noteProfile1HeaderView(own, view)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: own}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p != nil {
		t.Fatalf("proposed %x in a view whose entry was not journalled", p.BlockHash[:2])
	}
	if productionRefusedCount("view_journal_failed", "propose") != before+1 {
		t.Fatal("refused proposal not counted")
	}

	// The journal works again: the leader's next view is not refused.
	e.SetVoteJournal(&recordingJournal{})
	e.mu.Lock()
	err = e.advanceToView(view + 4)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if r := e.ProductionRefused(view + 4); r != "" {
		t.Fatalf("ProductionRefused(%d) = %q after a journalled entry", view+4, r)
	}
}

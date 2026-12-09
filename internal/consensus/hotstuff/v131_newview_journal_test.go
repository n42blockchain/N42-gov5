// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"testing"
)

// v131OrderJournal records the views it journals and, at each write, whether
// a NewView had already been emitted (it drains the output channel).
type v131OrderJournal struct {
	out        chan EngineOutput
	seen       []EngineOutput
	fail       bool
	newViewAt  map[ViewNumber]bool // journalled view -> NewView already out
	journalled []ViewNumber
}

func (j *v131OrderJournal) drain() {
	j.seen = append(j.seen, drainOutputs(j.out)...)
}

func (j *v131OrderJournal) JournalVote(st *ConsensusState) error {
	j.drain()
	if j.fail {
		return errors.New("journal write failed")
	}
	j.journalled = append(j.journalled, st.View)
	j.newViewAt[st.View] = countOutputs(j.seen, OutputBroadcast, MsgNewView) > 0
	return nil
}

// v131TCAsNextLeader brings the leader of view v+1 (profile 1, at view v) a
// timeout quorum for v from the other members.
func v131TCAsNextLeader(t *testing.T, fail bool) (*ConsensusEngine, *v131OrderJournal, ViewNumber) {
	t.Helper()
	setup := newTestSetup(t, 4)
	const v ViewNumber = 6
	next := int(LeaderForView(v+1, setup.vs))
	e, out := am33bEngine(t, setup, next, v, true)
	j := &v131OrderJournal{out: out, fail: fail, newViewAt: map[ViewNumber]bool{}}
	e.SetVoteJournal(j)
	for s := 0; s < 4 && e.CurrentView() == v; s++ {
		if s == next {
			continue
		}
		_ = am38Deliver(t, e, am38Timeout(setup, e, v, s, GenesisQC()))
	}
	// AM48 F8: a failed entry write leaves the node in v.
	want := v + 1
	if fail {
		want = v
	}
	if e.CurrentView() != want {
		t.Fatalf("view %d after a timeout quorum, want %d", e.CurrentView(), want)
	}
	j.drain()
	return e, j, v
}

// v1.3.1 G5 (AM38 item 9): the new leader's NewView leaves only after the
// view entry is journalled.
func TestV131NewViewAfterViewEntryJournal(t *testing.T) {
	_, j, v := v131TCAsNextLeader(t, false)
	if countOutputs(j.seen, OutputBroadcast, MsgNewView) != 1 {
		t.Fatal("no NewView from the new leader")
	}
	out, ok := j.newViewAt[v+1]
	if !ok {
		t.Fatalf("view %d entry never journalled (journalled %v)", v+1, j.journalled)
	}
	if out {
		t.Fatal("NewView emitted before the view entry was journalled")
	}
}

// A failed view-entry journal sends no NewView, and (AM48 F8) the node
// does not enter the view.
func TestV131NoNewViewWhenViewEntryJournalFails(t *testing.T) {
	_, j, _ := v131TCAsNextLeader(t, true)
	if n := countOutputs(j.seen, OutputBroadcast, MsgNewView); n != 0 {
		t.Fatalf("%d NewView sent although the view entry was not journalled", n)
	}
}

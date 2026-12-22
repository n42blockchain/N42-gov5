// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 in an in-process profile-1 fleet (p1Smoke): a wiped validator
// rejoins with the floor W0 + 2 from 2f+1 signed view reports and signs
// nothing at or below it; a genesis-only fleet gives the floor 2.

package hotstuff

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// v14Signed records the views in which node `who` signed a Round-1 vote, a
// CommitVote or a proposal.
type v14Signed struct {
	who   int
	views map[ViewNumber][]string
}

func (r *v14Signed) observe(from int, o EngineOutput) {
	if from != r.who || o.Message == nil {
		return
	}
	switch p := o.Message.Payload.(type) {
	case *Vote:
		r.views[p.View] = append(r.views[p.View], "vote")
	case *CommitVote:
		r.views[p.View] = append(r.views[p.View], "commit-vote")
	case *Proposal:
		r.views[p.View] = append(r.views[p.View], "proposal")
	}
}

// atOrBelow lists what was signed in views <= floor.
func (r *v14Signed) atOrBelow(floor ViewNumber) []string {
	var out []string
	for v, kinds := range r.views {
		if v <= floor {
			out = append(out, fmt.Sprintf("view %d: %v", v, kinds))
		}
	}
	sort.Strings(out)
	return out
}

func (r *v14Signed) above(floor ViewNumber) int {
	n := 0
	for v, kinds := range r.views {
		if v > floor {
			n += len(kinds)
		}
	}
	return n
}

// step lets the current leader propose, or, when none can (a leader that
// may not produce in its view), times every node out so a TC moves the
// fleet on.
func (s *p1Smoke) step(t *testing.T) {
	t.Helper()
	if s.propose() {
		return
	}
	for i, e := range s.engines {
		if err := timeoutNow(e); err != nil {
			t.Fatalf("node %d timeout: %v", i, err)
		}
	}
	s.pump()
}

// highestCert is the highest certificate view an engine holds.
func highestCert(e *ConsensusEngine) ViewNumber {
	e.mu.Lock()
	defer e.mu.Unlock()
	v := max(e.roundState.LockedQC().View, e.roundState.LastCommittedQC().View)
	if tc := e.roundState.HighestTC(); tc != nil {
		v = max(v, tc.View)
	}
	return v
}

// v14Wipe replaces node i with a fresh, journal-less engine that abstains.
func (s *p1Smoke) v14Wipe(t *testing.T, i int) (*ConsensusEngine, *dbVoteJournal) {
	t.Helper()
	e, ch := newP1Engine(t, s.setup, i)
	j := &dbVoteJournal{db: memdb.NewTestDB(t)}
	e.SetVoteJournal(j)
	e.StartNoJournalAbstain()
	s.engines[i], s.chans[i] = e, ch
	s.seen[i], s.commits[i] = map[types.Hash]bool{}, nil
	return e, j
}

// v14Rejoin runs V14-1 for node i against the other nodes' responders.
func (s *p1Smoke) v14Rejoin(t *testing.T, i int) *v14Net {
	t.Helper()
	net := newV14Net(fmt.Sprintf("p%d", i))
	for k, e := range s.engines {
		if k != i {
			net.addEngine(fmt.Sprintf("p%d", k), e)
		}
	}
	v14Collect(t, s.engines[i], net, v14Cfg(), 5*time.Second)
	s.pump()
	return net
}

// TestViewReportWipedValidatorRejoins: a four-node profile-1 fleet commits,
// validator 3 loses its datadir (no journal) and restarts abstaining. One
// round of signed reports from the three others gives W0 (their highest
// certificate) and the floor W0 + 2, journalled before the abstention ends.
// From then on validator 3 signs nothing in a view <= W0 + 2, votes above
// it, and the fleet keeps committing one chain.
func TestViewReportWipedValidatorRejoins(t *testing.T) {
	s := newP1Smoke(t)
	for step := 0; step < 400 && len(s.commits[3]) < 8; step++ {
		s.step(t)
	}
	if len(s.commits[3]) < 8 {
		t.Fatalf("fleet committed only %d blocks", len(s.commits[3]))
	}
	signedBefore := len(s.commits[0])

	w0 := max(highestCert(s.engines[0]), highestCert(s.engines[1]), highestCert(s.engines[2]))
	e3, j3 := s.v14Wipe(t, 3)
	// Sync stand-in: the wiped node re-imports the blocks it held.
	var known []types.Hash
	for h := range s.parent {
		known = append(known, h)
	}
	sort.Slice(known, func(a, b int) bool { return s.view[known[a]] < s.view[known[b]] })
	for _, h := range known {
		s.imported(3, h)
	}
	s.pump()

	rec := &v14Signed{who: 3, views: map[ViewNumber][]string{}}
	s.onRoute = rec.observe
	s.v14Rejoin(t, 3)

	// The signing check runs against the expected floor W0 + 2, before the
	// floor itself is compared, so a wrong floor shows up as a signature.
	want := w0 + 2
	if _, pending := e3.VoteFloor(); pending {
		t.Fatal("still abstaining after a complete round")
	}
	if got := e3.LockedQC().View; got != w0 {
		t.Fatalf("rejoined lock %d, want the reported W0 %d", got, w0)
	}
	for step := 0; step < 200 && rec.above(want) < 6; step++ {
		s.step(t)
	}
	if bad := rec.atOrBelow(want); len(bad) > 0 {
		t.Fatalf("validator 3 signed at or below W0 + 2 = %d: %v", want, bad)
	}
	if rec.above(want) == 0 {
		t.Fatalf("validator 3 never signed above W0 + 2 = %d", want)
	}
	floor, _ := e3.VoteFloor()
	if floor != want {
		t.Fatalf("rejoin floor %d, want W0 %d + 2", floor, w0)
	}
	if st := j3.load(t); st.VoteFloor != want || st.VoteFloorPending {
		t.Fatalf("journal: floor %d pending %v", st.VoteFloor, st.VoteFloorPending)
	}
	if len(s.commits[0]) <= signedBefore {
		t.Fatal("the fleet stopped committing after the rejoin")
	}
	// Validator 3's commits after the rejoin are node 0's chain.
	pos := map[types.Hash]int{}
	for k, h := range s.commits[0] {
		pos[h] = k
	}
	last := -1
	for _, h := range s.commits[3] {
		k, ok := pos[h]
		if !ok || k <= last {
			t.Fatalf("validator 3 committed %x off node 0's chain", h[:4])
		}
		last = k
	}
	t.Logf("W0 %d, floor %d; validator 3 signed %d messages above it; fleet commits %d -> %d",
		w0, floor, rec.above(floor), signedBefore, len(s.commits[0]))
}

// TestViewReportGenesisOnlyFleet: every responder holds only the genesis QC,
// so W0 = 0 and the floor is 2 (W0 + 2 always): the fresh validator signs
// nothing in views 1 and 2, and votes from view 3 on.
func TestViewReportGenesisOnlyFleet(t *testing.T) {
	s := newP1Smoke(t)
	e3, j3 := s.v14Wipe(t, 3)
	rec := &v14Signed{who: 3, views: map[ViewNumber][]string{}}
	s.onRoute = rec.observe
	s.v14Rejoin(t, 3)
	if _, pending := e3.VoteFloor(); pending {
		t.Fatal("still abstaining after a complete round")
	}
	const want = 2
	for step := 0; step < 200 && (rec.above(want) < 6 || len(s.commits[0]) < 5); step++ {
		s.step(t)
	}
	if bad := rec.atOrBelow(want); len(bad) > 0 {
		t.Fatalf("validator 3 signed at or below the floor 2: %v", bad)
	}
	floor, _ := e3.VoteFloor()
	if floor != want {
		t.Fatalf("genesis-only fleet: floor %d, want 2", floor)
	}
	if st := j3.load(t); st.VoteFloor != want || st.VoteFloorPending {
		t.Fatalf("journal: floor %d pending %v", st.VoteFloor, st.VoteFloorPending)
	}
	if rec.above(floor) == 0 || len(s.commits[0]) < 5 {
		t.Fatalf("validator 3 signed %d above the floor; fleet committed %d", rec.above(floor), len(s.commits[0]))
	}
}

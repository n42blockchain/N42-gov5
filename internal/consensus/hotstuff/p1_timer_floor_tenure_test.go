// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"math"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// Chain-94 genesis timing: blockIntervalMs 8000, baseTimeoutMs 6000,
// maxTimeoutMs 30000, leader tenure 8, rotate-on-timeout, 4 validators.
const (
	p1FloorIntervalMs = 8000
	p1FloorBaseMs     = 6000
	p1FloorMaxMs      = 30000
	p1FloorTenure     = 8
	p1FloorInterval   = p1FloorIntervalMs * time.Millisecond
)

// p1PacedSim drives the four-engine profile-1 network of p1Smoke (H2-v4,
// fixed genesis set, two-phase vote gate, real check/import events) on a
// virtual clock. Messages are delivered instantly. A leader may not propose
// before parent.time + I (header_profile / miner pacing, simulated here); a
// node's view deadline is armed at view entry for the engine's own
// Pacemaker.TimeoutDuration (what ResetForView arms), and when a deadline
// falls before the next paced proposal the node times out. With anchored
// set (AM46) the deadline is the one the engine itself armed: the engines
// run on the virtual clock, virtual time 0 being the genesis time
// p1SimGenesis, and read the parent stamps from the simulated proposals.
type p1PacedSim struct {
	*p1Smoke
	anchored  bool
	now       time.Duration
	deadline  []time.Duration
	seenView  []ViewNumber
	propTime  map[types.Hash]time.Duration
	propView  map[ViewNumber]time.Duration
	timeouts  int                 // view deadlines that fired
	tcViews   map[ViewNumber]bool // TCs seen on the wire
	timeoutAt []ViewNumber        // views in which a deadline fired
}

func newP1PacedSim(t *testing.T, baseMs, maxMs uint64) *p1PacedSim {
	t.Helper()
	s := &p1PacedSim{
		p1Smoke: &p1Smoke{
			t: t, setup: newTestSetup(t, 4),
			parent: map[types.Hash]types.Hash{}, txs: map[types.Hash]int{}, view: map[types.Hash]ViewNumber{},
			proposed: map[ViewNumber]bool{},
		},
		deadline: make([]time.Duration, 4),
		seenView: make([]ViewNumber, 4),
		propTime: map[types.Hash]time.Duration{},
		propView: map[ViewNumber]time.Duration{},
		tcViews:  map[ViewNumber]bool{},
	}
	for i := 0; i < 4; i++ {
		ch := make(chan EngineOutput, 1<<14)
		// The adapter's construction path (adapter.go InitEngine) for a
		// profile-1 chain with leader tenure and rotate-on-timeout.
		em := NewEpochManager(s.setup.vs)
		em.SetFixedSet()
		e := NewConsensusEngineWithEpochManager(ValidatorIndex(i), s.setup.keys[i], em, baseMs, maxMs, ch)
		e.leaderTenure = p1FloorTenure
		e.SetRotateOnTimeout(true, 0)
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(s.setup.vs)
		s.engines = append(s.engines, e)
		s.chans = append(s.chans, ch)
		s.commits = append(s.commits, nil)
		s.seen = append(s.seen, map[types.Hash]bool{})
	}
	s.onRoute = func(_ int, o EngineOutput) {
		if o.Message == nil {
			return
		}
		if tc := extractHighTCFromMessage(o.Message); tc != nil {
			s.tcViews[tc.View] = true
		}
	}
	return s
}

// p1SimGenesis is the genesis time G (s) of the anchored sim's grid.
const p1SimGenesis = 1700000000

// anchor switches the sim to the AM46 timer: every engine gets the slot grid
// on the virtual clock and its current view is re-armed as at a restart.
func (s *p1PacedSim) anchor() {
	s.anchored = true
	headerTime := func(h types.Hash) (uint64, bool) {
		pt, ok := s.propTime[h]
		return p1SimGenesis + uint64(pt/time.Second), ok
	}
	for i, e := range s.engines {
		e.SetProfile1ViewTimer(p1SimGenesis, p1FloorIntervalMs, headerTime)
		e.p1Timer.now = func() time.Time { return time.UnixMilli(p1SimGenesis*1000 + s.now.Milliseconds()) }
		e.mu.Lock()
		e.armAnchored(e.roundState.CurrentView(), 0)
		e.mu.Unlock()
		s.seenView[i] = e.CurrentView()
		s.deadline[i] = s.virtual(e.Pacemaker().Deadline())
	}
}

// virtual maps an anchored deadline back to virtual time.
func (s *p1PacedSim) virtual(t time.Time) time.Duration {
	return time.Duration(t.UnixMilli()-p1SimGenesis*1000) * time.Millisecond
}

func (s *p1PacedSim) refreshDeadlines() {
	for i, e := range s.engines {
		if v := e.CurrentView(); v != s.seenView[i] {
			s.seenView[i] = v
			if s.anchored {
				s.deadline[i] = s.virtual(e.Pacemaker().Deadline())
				continue
			}
			s.deadline[i] = s.now + e.Pacemaker().TimeoutDuration(e.roundState.ConsecutiveTimeouts())
		}
	}
}

// nextProposal reports the node that leads its current view and has not yet
// proposed, and the earliest time it may: parent.time + I (the genesis
// parent is old, so view 1 is not held back).
func (s *p1PacedSim) nextProposal() (int, time.Duration, bool) {
	for i, e := range s.engines {
		v := e.CurrentView()
		if LeaderForViewWithTenure(v, s.setup.vs, e.leaderTenure) != ValidatorIndex(i) || s.proposed[v] {
			continue
		}
		at := s.now
		if pt, ok := s.propTime[e.LockedQC().BlockHash]; ok && pt+p1FloorInterval > at {
			at = pt + p1FloorInterval
		}
		return i, at, true
	}
	return 0, 0, false
}

// step advances to the earlier of the next paced proposal and the earliest
// view deadline, and runs that event.
func (s *p1PacedSim) step() {
	s.pump()
	s.refreshDeadlines()
	next := time.Duration(math.MaxInt64)
	for _, d := range s.deadline {
		next = min(next, d)
	}
	if _, at, ok := s.nextProposal(); ok && at < next {
		s.now = at
		v := s.engines[0].CurrentView()
		if !s.propose() {
			s.t.Fatal("paced leader did not propose")
		}
		for h, pv := range s.view {
			if _, ok := s.propTime[h]; !ok {
				s.propTime[h], v = s.now, pv
			}
		}
		s.propView[v] = s.now
		s.refreshDeadlines()
		return
	}
	s.now = max(s.now, next)
	for i, e := range s.engines {
		if s.deadline[i] <= s.now {
			s.timeouts++
			s.timeoutAt = append(s.timeoutAt, e.CurrentView())
			_ = timeoutNow(e)
			s.deadline[i] = s.now + e.Pacemaker().TimeoutDuration(e.roundState.ConsecutiveTimeouts())
		}
	}
	s.pump()
	s.refreshDeadlines()
}

// committedViews returns the views of the blocks node 0 committed.
func (s *p1PacedSim) committedViews() map[ViewNumber]bool {
	out := map[ViewNumber]bool{}
	for _, h := range s.commits[0] {
		out[s.view[h]] = true
	}
	return out
}

// run steps until every node is past view `until` or virtual time passes limit.
func (s *p1PacedSim) run(until ViewNumber, limit time.Duration) {
	for s.now <= limit {
		done := true
		for _, e := range s.engines {
			if e.CurrentView() <= until {
				done = false
			}
		}
		if done {
			return
		}
		s.step()
	}
}

// TestProfile1TimerFloorFullTenureNoTimeout is the chain-94 timer ruling's
// regression: "a full 8-view tenure with no timeout at 8000/6000/30000".
//
// AM46: the effective timer (params.Profile1EffectiveTimeoutsMs through
// ChainConfig.HotStuffTimeoutsMs) is the genesis 6000/30000 (AM45 lifted it
// to 12000/60000), and the view-entry arm runs from the slot anchor. Armed
// that way validator 1 commits all eight views 8..15 of its tenure, each
// proposal paced I after its parent, and no view times out and no TC forms.
// The same 6000 ms armed at view entry (unanchored) times the second view
// of the tenure out before the paced proposal (6 s < 8 s), the TC jumps to
// the next tenure, and the tenure is cut short: the test discriminates.
func TestProfile1TimerFloorFullTenureNoTimeout(t *testing.T) {
	cfg := &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{
		BlockIntervalMs: p1FloorIntervalMs, BaseTimeoutMs: p1FloorBaseMs, MaxTimeoutMs: p1FloorMaxMs,
	}}
	base, maxT := cfg.HotStuffTimeoutsMs()
	if wb, wm := params.Profile1EffectiveTimeoutsMs(p1FloorBaseMs, p1FloorMaxMs, p1FloorIntervalMs); base != wb || maxT != wm {
		t.Fatalf("HotStuffTimeoutsMs = %d/%d, Profile1EffectiveTimeoutsMs = %d/%d", base, maxT, wb, wm)
	}
	if base != 6000 || maxT != 30000 {
		t.Fatalf("effective timer %d/%d, want 6000/30000 (AM46)", base, maxT)
	}

	// Tenure of validator 1 under tenure 8: views 8..15.
	const first, last = ViewNumber(p1FloorTenure), ViewNumber(2*p1FloorTenure - 1)
	limit := 40 * p1FloorInterval

	t.Run("AM46 anchored 6000/30000", func(t *testing.T) {
		s := newP1PacedSim(t, base, maxT)
		s.anchor()
		s.run(last+2, limit)
		if s.timeouts != 0 || len(s.tcViews) != 0 {
			t.Fatalf("%d view timeouts (views %v), %d TCs; want none", s.timeouts, s.timeoutAt, len(s.tcViews))
		}
		got := s.committedViews()
		for v := first; v <= last; v++ {
			if l := LeaderForViewWithTenure(v, s.setup.vs, p1FloorTenure); l != 1 {
				t.Fatalf("view %d leader %d, want 1", v, l)
			}
			if !got[v] {
				t.Fatalf("view %d of validator 1's tenure not committed (committed %v)", v, got)
			}
			pt, ok := s.propView[v]
			if !ok {
				t.Fatalf("no proposal for view %d", v)
			}
			if gap := pt - s.propView[v-1]; gap != p1FloorInterval {
				t.Fatalf("view %d proposed %v after view %d, want I = %v", v, gap, v-1, p1FloorInterval)
			}
		}
		for i, c := range s.commits {
			for k := range min(len(c), len(s.commits[0])) {
				if c[k] != s.commits[0][k] {
					t.Fatalf("node %d commit %d differs from node 0", i, k)
				}
			}
		}
		t.Logf("views %d..%d committed by validator 1, paced %v apart, 0 timeouts, 0 TCs (virtual %v)",
			first, last, p1FloorInterval, s.now)
	})

	t.Run("unanchored 6000/30000 times out", func(t *testing.T) {
		s := newP1PacedSim(t, p1FloorBaseMs, p1FloorMaxMs)
		s.run(last+2, limit)
		if s.timeouts == 0 || len(s.tcViews) == 0 {
			t.Fatalf("raw base: %d timeouts, %d TCs; the scenario does not discriminate", s.timeouts, len(s.tcViews))
		}
		// The field symptom: the second view of the tenure times out, the
		// TC jumps to the next tenure, and only the tenure's first view
		// commits.
		timedOutSecond := false
		for _, v := range s.timeoutAt {
			timedOutSecond = timedOutSecond || v == first+1
		}
		if !timedOutSecond {
			t.Fatalf("raw base: view %d did not time out (timeouts at %v)", first+1, s.timeoutAt)
		}
		got := s.committedViews()
		for v := first + 1; v <= last; v++ {
			if got[v] {
				t.Fatalf("raw base: view %d committed although view %d timed out", v, first+1)
			}
		}
		t.Logf("raw base: %d view timeouts at views %v, TCs at %v, committed %v", s.timeouts, s.timeoutAt, s.tcViews, got)
	})
}

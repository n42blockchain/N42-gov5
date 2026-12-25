// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Liveness of the V14-1 weak-sync join (JC amendment): every future-view
// Timeout join the v1.3 pin (9d2c521a) makes must still be made on profile 1,
// where the join now has to form a JC first and is refused without one. The
// same inputs must end at the same view with this node's Timeout sent there.

package hotstuff

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// joinDelivery is one future Timeout delivered to node 0.
type joinDelivery struct {
	sender int
	view   ViewNumber
}

// joinCase is one weak-sync join scenario.
type joinCase struct {
	name     string
	n        int
	epochLen uint64     // 0: epochs disabled
	tenure   uint64     // 0: tenure 1
	start    ViewNumber // node 0's restored view (lock below it)
	lock     ViewNumber // node 0's lock view (0: genesis)
	highQC   ViewNumber // the QC the Timeouts carry (0: genesis)
	dels     []joinDelivery
	joinAt   int        // index of the delivery that makes the join
	want     ViewNumber // the joined view
	after    ViewNumber // the view after the seeds (0: want; a TC moves it on)
}

// joinRun is what node 0 did with a case's deliveries.
type joinRun struct {
	view    ViewNumber
	phase   Phase
	sent    []ViewNumber // views of the Timeouts node 0 broadcast
	early   bool         // the view moved before joinAt
	jc      *JoinCertificate
	jcCheck error
}

// joinQC is a quorum QC of view v in the engine's vote domain.
func joinQC(t *testing.T, setup *testSetup, p1 bool, v ViewNumber) QuorumCertificate {
	t.Helper()
	if v == 0 {
		return GenesisQC()
	}
	hash := types.Hash{0xc0, byte(v), byte(v >> 8)}
	if !p1 {
		return *buildRealQC(t, setup, v, hash)
	}
	signers := make([]int, setup.vs.QuorumSize())
	for i := range signers {
		signers[i] = i
	}
	return p1QC(t, setup.keys, setup.vs, v, hash, H2V4VoteSigningMessage(p1TestIdentity, v, hash), signers...)
}

// runJoinCase delivers c's Timeouts to node 0, a profile-1 (V14-1) engine
// when p1, else the pin's non-profile-1 path.
func runJoinCase(t *testing.T, setup *testSetup, c joinCase, p1 bool) joinRun {
	t.Helper()
	var (
		e   *ConsensusEngine
		out chan EngineOutput
	)
	if c.epochLen > 0 {
		e, out = newEpochTestEngine(t, setup, 0, c.epochLen)
	} else {
		e, out = newTestEngine(t, setup, 0)
	}
	if p1 {
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(setup.vs)
	}
	if c.tenure > 1 {
		e.mu.Lock()
		e.leaderTenure = c.tenure
		e.mu.Unlock()
		e.SetRotateOnTimeout(true, 0)
	}
	start := c.start
	if start == 0 {
		start = e.CurrentView()
	}
	e.RestoreState(start, joinQC(t, setup, p1, c.lock), GenesisQC(), 0)
	signedUpTo(e, max(c.lock, c.highQC))
	high := joinQC(t, setup, p1, c.highQC)
	var run joinRun
	for i, d := range c.dels {
		tm := &TimeoutMessage{
			View: d.view, HighQC: high.Clone(), Sender: ValidatorIndex(d.sender),
			Signature: setup.keys[d.sender].Sign(e.timeoutSigningMessage(d.view)).Marshal(),
		}
		if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgTimeout, Payload: tm}}); err != nil {
			t.Fatalf("delivery %d (%d, %d): %v", i, d.sender, d.view, err)
		}
		if i < c.joinAt && e.CurrentView() != start {
			run.early = true
		}
	}
	for _, o := range drainOutputs(out) {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
			if tm := o.Message.Payload.(*TimeoutMessage); tm.Sender == 0 {
				run.sent = append(run.sent, tm.View)
			}
		}
	}
	run.view, run.phase = e.CurrentView(), e.CurrentPhase()
	e.mu.Lock()
	run.jc = e.joinCert.Clone()
	e.mu.Unlock()
	if run.jc != nil {
		b, err := EncodeJC(run.jc)
		if err == nil {
			var dec *JoinCertificate
			if dec, err = DecodeJC(b, int(setup.vs.Len())); err == nil {
				err = VerifyJC(p1TestIdentity, setup.vs, dec)
			}
		}
		run.jcCheck = err
	}
	return run
}

// pinJoinCases are the pin's future-view Timeout joins (chaos_test.go
// TestFPlusOneFutureTimeoutsRecoverScatteredViews and
// TestFPlusOneFutureTimeoutsWithNonGenesisHighQC, am38_timeout_highqc_test.go
// future rows, v14 TestJCWeakJoinJournalsJCBeforeTimeout) plus the shapes the
// fleet runs: Timeouts over different views, a lock above their high QC, the
// window edge, the epoch boundary at epochLength 200 and tenure 8.
func pinJoinCases() []joinCase {
	return []joinCase{
		{name: "pin-scattered-7", n: 7, start: 1, dels: []joinDelivery{{1, 5}, {1, 7}, {2, 6}, {3, 5}}, joinAt: 3, want: 5},
		{name: "pin-nongenesis-highqc-7", n: 7, start: 3, highQC: 2, dels: []joinDelivery{{1, 6}, {2, 8}, {3, 7}}, joinAt: 2, want: 6},
		{name: "spread-4", n: 4, start: 1, dels: []joinDelivery{{1, 5}, {3, 7}}, joinAt: 1, want: 5},
		// The two seeds and this node's Timeout(9) are a quorum at n = 4: TC(9).
		{name: "same-view-4-then-tc", n: 4, start: 2, dels: []joinDelivery{{2, 9}, {3, 9}}, joinAt: 1, want: 9, after: 10},
		{name: "three-views-7", n: 7, start: 10, dels: []joinDelivery{{4, 30}, {6, 12}, {5, 21}}, joinAt: 2, want: 12},
		{name: "highqc-below-lock-4", n: 4, start: 7, lock: 6, highQC: 3, dels: []joinDelivery{{1, 9}, {2, 11}}, joinAt: 1, want: 9},
		{name: "window-edge-7", n: 7, start: 5, dels: []joinDelivery{{1, 5 + FutureViewWindow}, {2, 5 + FutureViewWindow}, {6, 5 + FutureViewWindow}}, joinAt: 2, want: 5 + FutureViewWindow},
		{name: "beyond-window-ignored-7", n: 7, start: 5, dels: []joinDelivery{{1, 6 + FutureViewWindow}, {2, 8}, {3, 9}, {4, 8}}, joinAt: 3, want: 8},
		{name: "epoch200-boundary-7", n: 7, epochLen: 200, start: 198, dels: []joinDelivery{{1, 201}, {2, 203}, {3, 202}}, joinAt: 2, want: 201},
		{name: "epoch200-fleet-shape-7", n: 7, epochLen: 200, start: 24590, lock: 24589, dels: []joinDelivery{{2, 24605}, {5, 24601}, {6, 24603}}, joinAt: 2, want: 24601},
		{name: "tenure8-vat-7", n: 7, tenure: 8, start: 9, lock: 8, dels: []joinDelivery{{1, 16}, {2, 17}, {3, 24}}, joinAt: 2, want: 16},
		{name: "tenure8-mid-window-7", n: 7, tenure: 8, start: 3, dels: []joinDelivery{{1, 9}, {2, 10}, {3, 11}}, joinAt: 2, want: 9},
		{name: "tenure8-epoch200-7", n: 7, tenure: 8, epochLen: 200, start: 195, lock: 194, dels: []joinDelivery{{4, 200}, {5, 208}, {6, 201}}, joinAt: 2, want: 200},
	}
}

// TestJoinLivenessPinCasesStillJoin: every pin join still joins on profile 1
// with a verifying JC of view want - 1, at the view the pin's path picks.
func TestJoinLivenessPinCasesStillJoin(t *testing.T) {
	for _, c := range pinJoinCases() {
		t.Run(c.name, func(t *testing.T) {
			setup := newTestSetup(t, c.n)
			pin := runJoinCase(t, setup, c, false)
			v14 := runJoinCase(t, setup, c, true)
			for name, r := range map[string]joinRun{"pin path": pin, "profile 1": v14} {
				if r.early {
					t.Errorf("%s: joined before f+1 distinct senders", name)
				}
				after := c.after
				if after == 0 {
					after = c.want
				}
				if r.view != after || (after == c.want && r.phase != PhaseTimedOut) {
					t.Errorf("%s: view %d phase %s, want %d (TimedOut when no TC formed)", name, r.view, r.phase, after)
				}
				if fmt.Sprint(r.sent) != fmt.Sprintf("[%d]", c.want) {
					t.Errorf("%s: sent Timeouts %v, want [%d]", name, r.sent, c.want)
				}
			}
			if v14.jc == nil || v14.jcCheck != nil || v14.jc.View() != c.want-1 {
				t.Fatalf("profile 1: JC %+v (check %v), want a verifying JC of view %d", v14.jc, v14.jcCheck, c.want-1)
			}
		})
	}
}

// TestJoinLivenessRandomSweep: random honest deliveries (n 4, 7, 10;
// distinct senders, repeats, mixed views, epochs at 200, tenure 1 or 8) end
// at the same view on profile 1 and on the pin's path, and at the
// (f+1)-th highest distinct-sender view whenever that is a join.
func TestJoinLivenessRandomSweep(t *testing.T) {
	rng := rand.New(rand.NewSource(20261201))
	setups := map[int]*testSetup{4: newTestSetup(t, 4), 7: newTestSetup(t, 7), 10: newTestSetup(t, 10)}
	iters := 60
	if testing.Short() {
		iters = 15
	}
	for i := 0; i < iters; i++ {
		n := []int{4, 7, 10}[rng.Intn(3)]
		setup := setups[n]
		f := (n - 1) / 3
		c := joinCase{name: fmt.Sprint(i), n: n, start: ViewNumber(1 + rng.Intn(400))}
		if rng.Intn(2) == 0 {
			c.epochLen = 200
		}
		if rng.Intn(2) == 0 {
			c.tenure = 8
		}
		if c.start > 1 && rng.Intn(2) == 0 {
			c.lock = c.start - 1
		}
		k := f + 1 + rng.Intn(2)
		perm := rng.Perm(n - 1)
		best := map[int]ViewNumber{}
		for j := 0; j < k; j++ {
			s := perm[j] + 1
			for r := 0; r <= rng.Intn(2); r++ {
				v := c.start + 1 + ViewNumber(rng.Intn(int(FutureViewWindow)))
				c.dels = append(c.dels, joinDelivery{s, v})
				if v > best[s] {
					best[s] = v
				}
			}
		}
		// The pin's target over the whole stream: the (f+1)-th highest of the
		// senders' highest views. The stream may join earlier; then the two
		// paths must still agree.
		var views []ViewNumber
		for _, v := range best {
			views = append(views, v)
		}
		sort.Slice(views, func(a, b int) bool { return views[a] > views[b] })
		c.joinAt = len(c.dels) - 1
		pin := runJoinCase(t, setup, c, false)
		v14 := runJoinCase(t, setup, c, true)
		if pin.view != v14.view || fmt.Sprint(pin.sent) != fmt.Sprint(v14.sent) {
			t.Fatalf("case %d %+v: pin view %d sent %v, profile 1 view %d sent %v", i, c, pin.view, pin.sent, v14.view, v14.sent)
		}
		if v14.view == c.start {
			t.Fatalf("case %d %+v: no join with %d distinct senders (target %d)", i, c, len(best), views[f])
		}
		// The JC is of the last join's target minus one; a TC formed from the
		// seeds may have moved the view past it, never below it.
		if v14.jc == nil || v14.jcCheck != nil || v14.jc.View() >= v14.view {
			t.Fatalf("case %d: JC %+v check %v at view %d", i, v14.jc, v14.jcCheck, v14.view)
		}
		joined := false
		for _, w := range v14.sent {
			joined = joined || w == v14.jc.View()+1
		}
		if !joined {
			t.Fatalf("case %d: no Timeout sent in the JC's view %d: %v", i, v14.jc.View()+1, v14.sent)
		}
	}
}

// TestJoinLivenessFaultToleranceMismatchRefusesJoin: the join threshold and
// the JC size are both f + 1 of the set's FaultTolerance(), and a profile-1
// set must have f = ⌊(n - 1)/3⌋, the JC size DecodeJC checks. InitEngine
// on a profile-1 chain refuses a set built with any other f (InitEngine
// takes f from its caller), SetProfile1 panics on one, and a legacy chain
// keeps accepting it.
func TestJoinLivenessFaultToleranceMismatchRefusesJoin(t *testing.T) {
	full := newTestSetup(t, 7)
	for _, tc := range []struct {
		profile uint64
		f       uint32
		refused bool
	}{{1, 1, true}, {1, 3, true}, {1, 2, false}, {0, 1, false}} {
		hs := &params.HotStuffConfig{BaseTimeout: 1000, MaxTimeout: 2000, BaseTimeoutMs: 1000, MaxTimeoutMs: 2000}
		h := New(hs, &params.ChainConfig{N42Profile: tc.profile, HotStuff: hs})
		h.Authorize(full.validators[0].Address, full.keys[0])
		err := h.InitEngine(full.validators, tc.f)
		if got := errors.Is(err, ErrProfile1FaultTolerance); got != tc.refused || (!tc.refused && err != nil) {
			t.Fatalf("profile %d, n 7, f %d: InitEngine err %v, want refused %v", tc.profile, tc.f, err, tc.refused)
		}
	}
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("SetProfile1 accepted a set with f = 1 at n = 7")
		}
	}()
	e, _ := newTestEngine(t, full, 0)
	e.SetProfile1(NewValidatorSet(full.validators, 1))
}

// TestJoinCertSizeFollowsJoinThreshold: the JC of a join carries exactly the
// f + 1 Timeouts the join counted, f the set's FaultTolerance(), even on a
// set whose f is not ⌊(n - 1)/3⌋ (a legacy chain; profile 1 refuses such a
// set at init). Two Timeouts at f = 1, n = 7 join and form a 2-entry JC.
func TestJoinCertSizeFollowsJoinThreshold(t *testing.T) {
	full := newTestSetup(t, 7)
	setup := &testSetup{keys: full.keys, pubKeys: full.pubKeys, validators: full.validators, f: 1,
		vs: NewValidatorSet(full.validators, 1)}
	c := joinCase{n: 7, start: 1, dels: []joinDelivery{{1, 5}, {2, 6}}, joinAt: 1, want: 5}
	r := runJoinCase(t, setup, c, false)
	if r.view != 5 || r.jc == nil || len(r.jc.Entries) != 2 || r.jc.View() != 4 {
		t.Fatalf("f = 1, n = 7: view %d JC %+v, want view 5 and a 2-entry JC of view 4", r.view, r.jc)
	}
}

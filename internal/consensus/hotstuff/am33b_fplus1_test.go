// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile 1, AM33(b): a member holding f+1 valid Timeouts for its current
// view that has not timed out in it times out now (c += 1), however it
// entered the view, including through a TC embedded in a Timeout.

package hotstuff

import (
	"testing"

	prometheus "github.com/n42blockchain/N42/common/metrics"
)

func ownTimeoutsSent(out chan EngineOutput, me ValidatorIndex, view ViewNumber) int {
	n := 0
	for _, o := range drainOutputs(out) {
		if o.Type != OutputBroadcast || o.Message == nil || o.Message.Type != MsgTimeout {
			continue
		}
		if tm, ok := o.Message.Payload.(*TimeoutMessage); ok && tm.Sender == me && tm.View == view {
			n++
		}
	}
	return n
}

func fplus1Count() uint64 {
	return prometheus.GetOrCreateCounter(`hotstuff_timeout_sent_total{cause="fplus1"}`).Get()
}

func engineState(e *ConsensusEngine) (view ViewNumber, c uint32, timedOut bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v := e.roundState.CurrentView()
	return v, e.roundState.ConsecutiveTimeouts(), e.roundState.TimedOutInView(v)
}

// n = 7, f = 2: the third valid Timeout(v) from other members makes the node
// time out v at once (with n = 4 its own Timeout completes the TC as well).
func TestAM33bTimesOutAtFPlusOne(t *testing.T) {
	const v = 6
	setup := newTestSetup(t, 7)
	e, out := am33bEngine(t, setup, 0, v, true)
	_, c0, _ := engineState(e)
	before := fplus1Count()

	for _, s := range []int{1, 2} {
		if err := am38Deliver(t, e, am38Timeout(setup, e, v, s, GenesisQC())); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, to := engineState(e); to {
		t.Fatal("timed out after two Timeouts (f = 2 needs f+1 = 3)")
	}
	if err := am38Deliver(t, e, am38Timeout(setup, e, v, 3, GenesisQC())); err != nil {
		t.Fatal(err)
	}
	view, c, to := engineState(e)
	if view != v || !to {
		t.Fatalf("view %d timedOut %v, want view %d timed out", view, to, v)
	}
	if c != c0+1 {
		t.Fatalf("consecutive timeouts %d, want %d (c += 1)", c, c0+1)
	}
	if n := ownTimeoutsSent(out, 0, v); n != 1 {
		t.Fatalf("own Timeout(%d) sent %d times, want 1", v, n)
	}
	if got := fplus1Count() - before; got != 1 {
		t.Fatalf("timeout_sent{cause=fplus1} += %d, want 1", got)
	}

	// The fourth Timeout forms the TC (5 of 7) with ours; c is not raised again.
	if err := am38Deliver(t, e, am38Timeout(setup, e, v, 4, GenesisQC())); err != nil {
		t.Fatal(err)
	}
	if view, c2, _ := engineState(e); view != v+1 || c2 != c0+1 {
		t.Fatalf("after the TC: view %d c %d, want view %d c %d", view, c2, v+1, c0+1)
	}
}

// A forged signature does not count toward f+1.
func TestAM33bForgedTimeoutNotCounted(t *testing.T) {
	const v = 6
	setup := newTestSetup(t, 7)
	e, out := am33bEngine(t, setup, 0, v, true)
	for _, s := range []int{1, 2} {
		if err := am38Deliver(t, e, am38Timeout(setup, e, v, s, GenesisQC())); err != nil {
			t.Fatal(err)
		}
	}
	forged := am38Timeout(setup, e, v, 3, GenesisQC())
	forged.Signature = setup.keys[4].Sign(e.timeoutSigningMessage(v)).Marshal() // key 4 posing as 3
	_ = am38Deliver(t, e, forged)
	if _, _, to := engineState(e); to {
		t.Fatal("timed out on two valid Timeouts plus a forged one")
	}
	if n := ownTimeoutsSent(out, 0, v); n != 0 {
		t.Fatalf("own Timeout sent %d times, want 0", n)
	}
}

// Off profile 1 the timer alone times a view out (unchanged behaviour).
func TestAM33bNotOnOtherChains(t *testing.T) {
	const v = 6
	setup := newTestSetup(t, 7)
	e, _ := am33bEngine(t, setup, 0, v, false)
	for _, s := range []int{1, 2, 3} {
		if err := am38Deliver(t, e, am38Timeout(setup, e, v, s, GenesisQC())); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, to := engineState(e); to {
		t.Fatal("non-profile-1 engine timed out on f+1 Timeouts")
	}
}

// The node entered v through a TC embedded in a Timeout(v). That Timeout
// and the Timeout(v)s received while still in v-1 all count: f+1, time out.
func TestAM33bEnteredThroughEmbeddedTC(t *testing.T) {
	const v = 6
	setup := newTestSetup(t, 7)
	e, out := am33bEngine(t, setup, 0, v-1, true)
	_, c0, _ := engineState(e)

	// While at v-1: two Timeout(v)s, kept as future observations (f = 2).
	for _, s := range []int{1, 2} {
		if err := am38Deliver(t, e, am38Timeout(setup, e, v, s, GenesisQC())); err != nil {
			t.Fatal(err)
		}
	}
	if view, _, _ := engineState(e); view != v-1 {
		t.Fatalf("two future Timeouts moved the view to %d", view)
	}

	// Timeout(v) from member 3 carrying TC(v-1): the TC moves the node to v,
	// then all three Timeout(v)s count.
	tm := am38Timeout(setup, e, v, 3, GenesisQC())
	tm.HighTC = p1TestTC(t, setup, v-1)
	if err := am38Deliver(t, e, tm); err != nil {
		t.Fatal(err)
	}
	view, c, to := engineState(e)
	if view != v || !to {
		t.Fatalf("view %d timedOut %v, want view %d timed out", view, to, v)
	}
	if c != c0+1 {
		t.Fatalf("consecutive timeouts %d, want %d", c, c0+1)
	}
	if n := ownTimeoutsSent(out, 0, v); n != 1 {
		t.Fatalf("own Timeout(%d) sent %d times, want 1", v, n)
	}
}

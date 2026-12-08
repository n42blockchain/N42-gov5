// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 item 1 on a start with a stored view: the node announces its view
// with a Timeout at once (mxup VIEW 3136, where the restarted leader of the
// next tenure missed TC(3129) and lost the tenure waiting for its timer).

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// A follower that restarted into its stored view announces it once: one
// Timeout(v), then neither a second start announcement nor a caught-up
// report sends another.
func TestAM42StartAnnouncesStoredView(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	sent, err := e.AnnounceStartView(v)
	if err != nil || !sent {
		t.Fatalf("AnnounceStartView = %v, %v; want a Timeout", sent, err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("%d Timeouts, want 1", n)
	}
	if sent, err := e.AnnounceStartView(v); err != nil || sent {
		t.Fatalf("second announcement = %v, %v; want nothing", sent, err)
	}
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	if got := drainOutputs(out); len(got) != 0 {
		t.Fatalf("caught-up report after the start announcement acted again: %+v", got)
	}
}

// A view this node timed out in before the restart gets its Timeout again.
func TestAM42StartResendsRestoredTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	e.RestoreHighestTimeoutView(v)
	if sent, err := e.AnnounceStartView(v); err != nil || !sent {
		t.Fatalf("AnnounceStartView = %v, %v; want the Timeout re-sent", sent, err)
	}
	got := drainOutputs(out)
	if findVote(got) != nil || countOutputs(got, OutputBroadcast, MsgTimeout) != 1 {
		t.Fatalf("want one Timeout(%d) and no vote: %+v", v, got)
	}
}

// A node that already voted in its stored view sends no Timeout; the caller
// opens R3(a) instead.
func TestAM42StartAfterVoteSendsNoTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	e.RestoreVoteCommitments(v, types.Hash{0x61}, 0, types.Hash{})
	if sent, err := e.AnnounceStartView(v); err != nil || sent {
		t.Fatalf("AnnounceStartView = %v, %v; want no Timeout", sent, err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatalf("%d Timeouts after a vote in the view", n)
	}
}

// The leader of its start view announces it by its proposal, not by a
// Timeout; a view the node has already left is not announced.
func TestAM42StartLeaderAndStaleViewSendNothing(t *testing.T) {
	setup := newTestSetup(t, 4)
	lead := ViewNumber(0)
	for v := ViewNumber(2); v < 64; v++ {
		if LeaderForView(v, setup.vs) == 0 {
			lead = v
			break
		}
	}
	if lead == 0 {
		t.Fatal("no view led by validator 0")
	}
	e, out, _ := e7aEngine(t, setup, lead)
	if sent, err := e.AnnounceStartView(lead); err != nil || sent {
		t.Fatalf("leader: AnnounceStartView = %v, %v; want no Timeout", sent, err)
	}
	if sent, err := e.AnnounceStartView(lead - 1); err != nil || sent {
		t.Fatalf("stale view: AnnounceStartView = %v, %v; want nothing", sent, err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatalf("%d Timeouts", n)
	}
}

// The announced Timeout is durable, and a valid proposal for the view that
// arrives after it gets no vote (E7a).
func TestAM42StartAnnounceDurableThenNoVote(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, j := e7aEngine(t, setup, v)
	if sent, err := e.AnnounceStartView(v); err != nil || !sent {
		t.Fatalf("AnnounceStartView = %v, %v; want a Timeout", sent, err)
	}
	if st := j.load(t); st == nil || st.HighestTimeoutView < v {
		t.Fatalf("Timeout(%d) not journalled: %+v", v, st)
	}
	drainOutputs(out)
	e7aPropose(t, e, setup, v, types.Hash{0x77}, true)
	if findVote(drainOutputs(out)) != nil {
		t.Fatal("voted in the view announced with a Timeout")
	}
}

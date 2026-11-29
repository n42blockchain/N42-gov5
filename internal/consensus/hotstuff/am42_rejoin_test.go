// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 (MIXED_PRODUCTION_STANDARD): on leaving catch-up a node resets its
// view timer to the base timeout, votes on a standing proposal if it may,
// and otherwise announces its view with a Timeout; in back-off it
// re-broadcasts at least once per base timeout.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

const am42Base = time.Second // e7aEngine's base timeout (1000 ms)

// am42Standing leaves a checked proposal for view standing without a vote:
// it arrived while the parent (justify block) was still importing, and the
// parent's import was recorded without an import event, as catch-up does.
func am42Standing(t *testing.T, e *ConsensusEngine, setup *testSetup, view ViewNumber, checked bool) types.Hash {
	t.Helper()
	parent, blk := types.Hash{0x51, byte(view)}, types.Hash{0x52, byte(view)}
	justify := GenesisQC()
	justify.BlockHash = parent
	e7aProposeJustified(t, e, setup, view, blk, false, justify)
	e.mu.Lock()
	e.importedParents[blk] = parent
	if checked {
		e.checkedBlocks[blk] = true
	}
	e.rememberImported(parent, types.Hash{})
	e.roundState.consecutiveTimeouts = 5 // deep in back-off
	e.mu.Unlock()
	return blk
}

func am42Remaining(e *ConsensusEngine) time.Duration { return e.Pacemaker().Remaining() }

// A checked standing proposal is voted on at once, the timer is back at the
// base timeout although c = 5, and a second report of the same exit does
// nothing (no double vote, no Timeout).
func TestAM42CaughtUpVotesStandingProposal(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	blk := am42Standing(t, e, setup, v, true)
	if findVote(drainOutputs(out)) != nil {
		t.Fatal("voted before catch-up ended")
	}
	if e.Pacemaker().TimeoutDuration(5) <= am42Base {
		t.Fatal("test setup: c = 5 must back off above the base timeout")
	}
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	got := drainOutputs(out)
	if vote := findVote(got); vote == nil || vote.View != v || vote.BlockHash != blk {
		t.Fatalf("no vote on the standing proposal: %+v", got)
	}
	if countOutputs(got, OutputBroadcast, MsgTimeout) != 0 {
		t.Fatal("Timeout sent although the node voted")
	}
	if r := am42Remaining(e); r > am42Base {
		t.Fatalf("timer %v after catch-up, want <= base %v", r, am42Base)
	}
	if e.ConsecutiveTimeouts() != 5 {
		t.Fatalf("consecutive timeouts changed to %d", e.ConsecutiveTimeouts())
	}
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	if got := drainOutputs(out); len(got) != 0 {
		t.Fatalf("second caught-up report acted again: %+v", got)
	}
}

// An unchecked proposal cannot be voted: the node announces its view with
// Timeout(v) at once, and E7a then forbids the vote in v.
func TestAM42CaughtUpTimesOutWithoutVote(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	blk := am42Standing(t, e, setup, v, false)
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	got := drainOutputs(out)
	if findVote(got) != nil || countOutputs(got, OutputBroadcast, MsgTimeout) != 1 {
		t.Fatalf("want Timeout(%d) and no vote: %+v", v, got)
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: blk, ParentHash: types.Hash{0x51, byte(v)}}); err != nil {
		t.Fatal(err)
	}
	if findVote(drainOutputs(out)) != nil {
		t.Fatal("voted in v after the caught-up Timeout(v)")
	}
}

// A node that timed out in v during the pull does not vote in v when it
// catches up: it re-sends its Timeout and waits for TC(v).
func TestAM42TimedOutDuringPullDoesNotVote(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	e7aSendTimeout(t, e, out, v)
	am42Standing(t, e, setup, v, true)
	drainOutputs(out)
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	got := drainOutputs(out)
	if findVote(got) != nil {
		t.Fatal("voted in a view timed out during the pull")
	}
	if countOutputs(got, OutputBroadcast, MsgTimeout) != 1 {
		t.Fatalf("Timeout(%d) not re-sent: %+v", v, got)
	}
}

// In back-off the Timeout is re-broadcast once per base timeout: after the
// first Timeout and after each repeat the timer is armed at the base.
func TestAM42RebroadcastAtBaseRate(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	e.mu.Lock()
	e.roundState.consecutiveTimeouts = 6
	e.mu.Unlock()
	for i := 0; i < 3; i++ {
		if err := timeoutNow(e); err != nil {
			t.Fatal(err)
		}
		if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
			t.Fatalf("fire %d: %d Timeouts, want 1", i, n)
		}
		if r := am42Remaining(e); r > am42Base || r < am42Base/2 {
			t.Fatalf("fire %d: next re-broadcast in %v, want the base %v", i, r, am42Base)
		}
	}
}

// The pacemaker signals a re-arm on every deadline reset, so a loop waiting
// on a long back-off timer takes an earlier deadline at once.
func TestAM42PacemakerRearmsOnReset(t *testing.T) {
	p := NewPacemaker(1000, 60000)
	ch := p.RearmChan()
	p.ResetForView(3, 6)
	select {
	case <-ch:
	default:
		t.Fatal("no re-arm signal on a deadline reset")
	}
	p.ResetForView(3, 0)
	p.ResetForView(3, 0) // coalesced, never blocks
	select {
	case <-ch:
	default:
		t.Fatal("no re-arm signal")
	}
	if p.Remaining() > time.Second {
		t.Fatalf("earlier deadline not taken: %v", p.Remaining())
	}
}

// A leader gated as behind gives its view up at once, once.
func TestAM42BehindLeaderTimesOutNow(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	if err := e.TimeoutViewNow(v); err != nil {
		t.Fatal(err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("%d Timeouts, want 1", n)
	}
	if err := e.TimeoutViewNow(v); err != nil {
		t.Fatal(err)
	}
	if err := e.TimeoutViewNow(v - 1); err != nil {
		t.Fatal(err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatalf("repeat or stale call sent %d Timeouts", n)
	}
}

package hotstuff

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// A direct stream takes the road of gossip: a message whose signature is false
// costs the peer that brought it, never reaches the engine and is not sent on;
// the true one after it is given to the engine once.
func TestDirectStreamTakesTheChecks(t *testing.T) {
	setup := newTestSetup(t, 4)
	n := newRepeatNode(t, setup, 0, "c")
	good := repeatTimeout(n.e, setup, 1)
	bad := repeatTimeout(n.e, setup, 1)
	bad.Payload.(*TimeoutMessage).Signature = repeatTimeout(n.e, setup, 2).Payload.(*TimeoutMessage).Signature
	from := peer.ID("b")
	left := func() time.Duration { return n.s.checkCost.strangers.left }

	before := left()
	if n.s.directStreamMessage(n.e, vtfGossip(t, bad), from, time.Time{}) {
		t.Fatal("a false signature is sent on")
	}
	if left() >= before {
		t.Fatal("the failed check cost its peer nothing")
	}
	if !n.s.passed.empty() {
		t.Fatal("a false message is remembered")
	}
	if !n.s.directStreamMessage(n.e, vtfGossip(t, good), from, time.Time{}) {
		t.Fatal("the true message is not taken")
	}
	if n.s.directStreamMessage(n.e, vtfGossip(t, good), from, time.Time{}) {
		t.Fatal("a repeat at once is given to the engine again")
	}
}

// Both direct roads stop at a full line, and a request does not wait longer
// than the one that asks.
func TestDirectRoadsStopAtAFullLine(t *testing.T) {
	setup := newTestSetup(t, 4)
	n := newRepeatNode(t, setup, 0, "c")
	msg := repeatTimeout(n.e, setup, 1)
	envelope, err := EncodeH2V4Envelope(H2V4Envelope{Identity: p1TestIdentity, Message: msg})
	if err != nil {
		t.Fatal(err)
	}

	line := n.s.checkCost.strangerLine
	line.inside.Store(waitStrangers)
	if got := n.s.handleConsensusMsg(envelope, "b"); got != consensusMsgRateLimited {
		t.Fatalf("full line: answer %d, want 2", got)
	}
	if n.s.directStreamMessage(n.e, vtfGossip(t, msg), "b", time.Time{}) {
		t.Fatal("full line: a direct stream is taken")
	}
	line.inside.Store(0)

	// Strangers in debt, and another of their messages has the turn.
	n.s.checkCost.failed("x", time.Minute, time.Now())
	line.turn <- struct{}{}
	start := time.Now()
	if got := n.s.handleConsensusMsg(envelope, "d"); got != consensusMsgRateLimited {
		t.Fatalf("in debt: answer %d, want 2", got)
	}
	if took := time.Since(start); took < consensusMsgSendTimeout/4 || took >= consensusMsgSendTimeout {
		t.Fatalf("answered after %v", took)
	}
	if n := line.inside.Load(); n != 0 {
		t.Fatalf("%d messages left in the line", n)
	}
}

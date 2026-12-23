package hotstuff

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// noTopic takes what a node passes on.
type noTopic struct{ P2PPublisher }

func (noTopic) PublishToTopic(context.Context, string, []byte, ...pubsub.PubOpt) error { return nil }

// Every road on which a failed check costs a peer something counts it and names
// the peer, with none of its messages held or dropped. A good message counts
// nothing.
func TestEveryChargeIsCountedAndNamed(t *testing.T) {
	setup := newTestSetup(t, 4)
	falseSignature := func(n *loadNode) *ConsensusMsg {
		m := repeatTimeout(n.e, setup, 1)
		m.Payload.(*TimeoutMessage).Signature = repeatTimeout(n.e, setup, 2).Payload.(*TimeoutMessage).Signature
		return m
	}
	falseCert := func(n *loadNode) *ConsensusMsg {
		q := p1VoteQC(t, setup, p1TestIdentity, repeatView-1, aaHash(1))
		q.BlockHash = aaHash(2) // the votes were for another block
		return &ConsensusMsg{Type: MsgTimeout, Payload: am38Timeout(setup, n.e, repeatView, 1, q)}
	}
	// A good vote with a false certificate riding along.
	falseHighTC := func(n *loadNode) *ConsensusMsg {
		m := vtfVote(setup, n.e, repeatView, 2, types.Hash{0x50})
		m.Payload.(*Vote).HighTC = &TimeoutCertificate{View: repeatView - 1, Signers: []bool{true, true, true, false},
			AggregateSignature: setup.keys[3].Sign([]byte{1}).Marshal()}
		return m
	}
	farAhead := func(n *loadNode) *ConsensusMsg {
		m := &ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(n.e, setup, repeatView+FutureViewWindow+10, 1, 1)}
		m.Payload.(*TimeoutMessage).Signature = setup.keys[3].Sign([]byte{1}).Marshal()
		return m
	}
	request := func(n *loadNode, from peer.ID, m *ConsensusMsg) {
		envelope, err := EncodeH2V4Envelope(H2V4Envelope{Identity: p1TestIdentity, Message: m})
		if err != nil {
			t.Fatal(err)
		}
		n.s.handleConsensusMsg(envelope, from)
	}
	roads := map[string]struct {
		send func(*loadNode, peer.ID, *ConsensusMsg)
		bad  func(*loadNode) *ConsensusMsg
	}{
		"gossip": {func(n *loadNode, from peer.ID, m *ConsensusMsg) {
			n.validate(context.Background(), from, &pubsub.Message{Message: &pb.Message{Data: vtfGossip(t, m)}, ReceivedFrom: from})
		}, falseSignature},
		"gossip, certificate that rides along": {func(n *loadNode, from peer.ID, m *ConsensusMsg) {
			n.validate(context.Background(), from, &pubsub.Message{Message: &pb.Message{Data: vtfGossip(t, m)}, ReceivedFrom: from})
		}, falseHighTC},
		"gossip, far ahead": {func(n *loadNode, from peer.ID, m *ConsensusMsg) {
			n.validate(context.Background(), from, &pubsub.Message{Message: &pb.Message{Data: vtfGossip(t, m)}, ReceivedFrom: from})
		}, farAhead},
		"held gossip": {func(n *loadNode, from peer.ID, m *ConsensusMsg) {
			n.s.judgeHeld(heldMessage{from, vtfGossip(t, m)}, "topic", &encoder.SszNetworkEncoder{})
		}, falseSignature},
		"direct stream": {func(n *loadNode, from peer.ID, m *ConsensusMsg) {
			n.s.directStreamMessage(n.e, vtfGossip(t, m), from, time.Time{})
		}, falseSignature},
		"request, signature":   {request, falseSignature},
		"request, certificate": {request, falseCert},
	}
	for name, road := range roads {
		for _, from := range []peer.ID{"configured", "stranger"} {
			t.Run(name+"/"+string(from), func(t *testing.T) {
				n := newLoadNode(t, setup, "configured")
				n.s.p2p = noTopic{n.s.p2p}
				b := n.s.checkCost
				var wait []time.Duration
				b.after = func(d time.Duration, _ func()) *time.Timer { wait = append(wait, d); return nil }
				before := metricCheckCharges.Get()
				road.send(n, from, road.bad(n))
				if got := metricCheckCharges.Get() - before; got != 1 {
					t.Fatalf("%d charges counted, want 1", got)
				}
				b.mu.Lock()
				line, checks := chargeLine(b.charged)
				b.mu.Unlock()
				if checks != 1 || !strings.Contains(line, from.String()+": 1 checks") || len(wait) != 1 || wait[0] != time.Minute {
					t.Fatalf("line %q, %d checks, timers %v", line, checks, wait)
				}
				if l, _, _ := b.line(from); l.shed.Load() != 0 {
					t.Fatal("a message was dropped")
				}
				road.send(n, from, repeatTimeout(n.e, setup, 2))
				if got := metricCheckCharges.Get() - before; got != 1 {
					t.Fatalf("%d charges after a good message, want 1", got)
				}
			})
		}
	}
}

// One line for all charges of a minute, the costliest peer first; the next minute
// starts with the next charge, and a budget nobody is charged on writes nothing.
func TestChargesMakeOneLineAMinute(t *testing.T) {
	now := time.Now()
	b := newCheckBudget([]peer.ID{"m0", "m1"}, now)
	var flush []func()
	b.after = func(_ time.Duration, f func()) *time.Timer { flush = append(flush, f); return nil }
	micros := metricCheckChargedMicros.Get()
	for _, c := range []struct {
		from peer.ID
		cost time.Duration
	}{{"m0", time.Millisecond}, {"m1", 2 * time.Millisecond}, {"m1", 2 * time.Millisecond}, {"s0", time.Millisecond}, {"s1", time.Millisecond}} {
		b.failed(c.from, c.cost, now)
	}
	want := peer.ID("m1").String() + ": 2 checks, 4ms; not configured, last " + peer.ID("s1").String() + ": 2 checks, 2ms; " +
		peer.ID("m0").String() + ": 1 checks, 1ms"
	if line, checks := chargeLine(b.charged); line != want || checks != 5 || len(flush) != 1 {
		t.Fatalf("line %q, want %q; %d checks, %d timers", line, want, checks, len(flush))
	}
	if got := metricCheckChargedMicros.Get() - micros; got != 7000 {
		t.Fatalf("%d microseconds counted, want 7000", got)
	}
	flush[0]()
	if b.charged != nil {
		t.Fatal("the line did not end its minute")
	}
	b.failed("m0", time.Millisecond, now)
	if line, _ := chargeLine(b.charged); len(flush) != 2 || line != peer.ID("m0").String()+": 1 checks, 1ms" {
		t.Fatalf("next minute: line %q, %d timers", line, len(flush))
	}
}

// The line reaches the log by the timer a node has. The test runs itself again to
// read what is written.
func TestChargeLineIsLogged(t *testing.T) {
	if os.Getenv("N42_TEST_CHARGE_LINE") != "" {
		b := newCheckBudget([]peer.ID{"m0"}, time.Now())
		after := b.after
		b.after = func(_ time.Duration, f func()) *time.Timer { return after(10*time.Millisecond, f) }
		b.failed("m0", time.Millisecond, time.Now())
		time.Sleep(500 * time.Millisecond)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestChargeLineIsLogged$")
	cmd.Env = append(os.Environ(), "N42_TEST_CHARGE_LINE=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if s := string(out); strings.Count(s, "peers charged for false consensus messages") != 1 || !strings.Contains(s, peer.ID("m0").String()+": 1 checks, 1ms") {
		t.Fatalf("the log has no such line: %s", s)
	}
}

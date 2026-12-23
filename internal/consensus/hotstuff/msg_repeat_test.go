package hotstuff

import (
	"context"
	"encoding/binary"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// repeatNode is one member of a net where nothing moves but requests of
// /rpc/consensus_msg/1 along the given lines.
type repeatNode struct {
	id    peer.ID
	s     *Service
	e     *ConsensusEngine
	links []*repeatNode

	mu  sync.Mutex
	got []repeatGot
}

type repeatGot struct {
	from   peer.ID
	signer ValidatorIndex
	answer byte
}

func (n *repeatNode) ServeConsensusMsgs(func([]byte, peer.ID) byte) {}
func (n *repeatNode) ConsensusMsgPeers() (ids []peer.ID) {
	for _, l := range n.links {
		ids = append(ids, l.id)
	}
	return ids
}

func (n *repeatNode) SendConsensusMsg(_ context.Context, pid peer.ID, envelope []byte, _ time.Duration) (byte, error) {
	for _, l := range n.links {
		if l.id == pid {
			return l.receive(envelope, n.id), nil
		}
	}
	return 0, ErrConsensusMsgUnsupported
}

func (n *repeatNode) receive(envelope []byte, from peer.ID) byte {
	answer := n.s.handleConsensusMsg(envelope, from)
	signer, _ := timeoutSignerAt(envelope)
	n.mu.Lock()
	n.got = append(n.got, repeatGot{from, signer, answer})
	n.mu.Unlock()
	return answer
}

func (n *repeatNode) received() []repeatGot {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]repeatGot(nil), n.got...)
}

// waitFor waits until n received want messages and then a little longer, so
// that one too many is seen.
func (n *repeatNode) waitFor(t *testing.T, want int) []repeatGot {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); len(n.received()) < want && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	got := n.received()
	if len(got) != want {
		t.Fatalf("%s received %+v, want %d messages", n.id, got, want)
	}
	return got
}

const repeatView = ViewNumber(20)

func newRepeatNode(t *testing.T, setup *testSetup, index int, id peer.ID) *repeatNode {
	t.Helper()
	e, _ := newTestEngine(t, setup, index)
	e.SetProfile1(setup.vs)
	e.EnableH2V4(p1TestIdentity)
	e.mu.Lock()
	err := e.advanceToView(repeatView)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	s := vtfService(t, e)
	s.passed, s.checkCost, s.far = newPassedMessages(), newCheckBudget(nil, time.Now()), newFarMessages(nil)
	s.h2V4Identity = &p1TestIdentity
	n := &repeatNode{id: id, s: s, e: e}
	s.p2p = repeatP2P{&hsTP2P{}, n}
	s.startConsensusMsgs()
	if s.consensusMsgLimit == nil {
		t.Fatal("the protocol is not served")
	}
	s.consensusMsgLimit.window = func() time.Duration { return time.Minute } // the test engine's is far shorter
	return n
}

// repeatP2P adds the request transport to a publisher.
type repeatP2P struct {
	P2PPublisher
	*repeatNode
}

func repeatLink(a, b *repeatNode) { a.links, b.links = append(a.links, b), append(b.links, a) }

func repeatTimeout(e *ConsensusEngine, setup *testSetup, signer int) *ConsensusMsg {
	return &ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(e, setup, repeatView, signer, signer)}
}

// age makes everything n passed on look older by d.
func (n *repeatNode) age(d time.Duration) {
	n.s.passed.mu.Lock()
	defer n.s.passed.mu.Unlock()
	for _, s := range n.s.passed.senders {
		for _, ms := range s.have {
			for i := range ms {
				ms[i].at, ms[i].sentAt = ms[i].at.Add(-d), ms[i].sentAt.Add(-d)
			}
		}
	}
}

func (n *repeatNode) holdsTimeoutOf(signer ValidatorIndex) bool {
	return n.s.passed.known(messageName{passedKey: passedKey{MsgTimeout, repeatView}, sender: signer}, 0, time.Now()) ||
		len(n.s.passed.entriesLocked(messageName{passedKey: passedKey{MsgTimeout, repeatView}, sender: signer})) > 0
}

// a - b - c in a silent net: c missed the first copy of a's Timeout. When a
// repeats it, c gets it through b although no other message moves, and b
// never sends it back to a.
func TestTimeoutRepeatReachesThroughAnother(t *testing.T) {
	setup := newTestSetup(t, 4)
	a, b, c := newRepeatNode(t, setup, 1, "a"), newRepeatNode(t, setup, 2, "b"), newRepeatNode(t, setup, 3, "c")
	repeatLink(a, b)
	repeatLink(b, c)
	msg := repeatTimeout(a.e, setup, 1)
	if give, forward, err := b.s.judgeMessage(b.e, msg, "a", true); !give || !forward || err != nil {
		t.Fatalf("first copy at b: %v %v %v", give, forward, err)
	}

	a.s.sendConsensusMsgDirect(msg) // too early for b to pass it on again
	b.waitFor(t, 1)
	c.waitFor(t, 0)

	b.age(passedAgain)
	b.s.consensusMsgLimit = newConsensusMsgLimiter(consensusMsgWindow(b.e)) // the window has passed as well
	a.s.sendConsensusMsgDirect(msg)
	b.waitFor(t, 2)
	if got := c.waitFor(t, 1); got[0] != (repeatGot{"b", 1, consensusMsgTaken}) {
		t.Fatalf("c received %+v, want a's Timeout from b, taken", got)
	}
	if !c.holdsTimeoutOf(1) {
		t.Fatal("c does not hold a's Timeout")
	}
	a.waitFor(t, 0)

	// Once b's view is past the Timeout's, it passes it on no more.
	b.age(passedAgain)
	b.e.mu.Lock()
	err := b.e.advanceToView(repeatView + 1)
	b.e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	b.s.passOnByRequest(b.e, msg, "a")
	c.waitFor(t, 1)
}

// b passes on the Timeouts of all others: its own reaches c, first, and each
// of the others is taken, too.
func TestTimeoutRepeatLeavesRoomForOwn(t *testing.T) {
	setup := newTestSetup(t, 7)
	b, c := newRepeatNode(t, setup, 1, "b"), newRepeatNode(t, setup, 0, "c")
	repeatLink(b, c)
	b.s.noteOwnTimeout(repeatTimeout(b.e, setup, 1), false)
	for i, signer := range []int{2, 3, 4, 5, 6} {
		b.s.passOnByRequest(b.e, repeatTimeout(b.e, setup, signer), "x")
		got := c.waitFor(t, i+2)
		if got[0].signer != 1 {
			t.Fatalf("c received %+v first, want b's own", got[0])
		}
	}
	// The signer c itself is the sixth: it is taken, though it tells c nothing.
	b.s.passOnByRequest(b.e, repeatTimeout(b.e, setup, 0), "x")
	for _, g := range c.waitFor(t, 7) {
		if g.answer != consensusMsgTaken {
			t.Fatalf("answer %d for signer %d, want taken", g.answer, g.signer)
		}
	}
	// The same ones again within the window are surplus: answered, no harm.
	b.s.sendConsensusMsgDirect(repeatTimeout(b.e, setup, 1))
	if got := c.waitFor(t, 8); got[7].answer != consensusMsgRateLimited {
		t.Fatalf("b's own a second time: answer %d, want %d", got[7].answer, consensusMsgRateLimited)
	}
}

// Signers that are not in the committee, and a high QC whose length is a lie,
// are answered 1 and leave no entry in the sender's budget.
func TestTimeoutMadeUpSignersFillNothing(t *testing.T) {
	setup := newTestSetup(t, 4)
	c := newRepeatNode(t, setup, 0, "c")
	envelope := func(msg *ConsensusMsg) []byte {
		env, err := EncodeH2V4Envelope(H2V4Envelope{Identity: p1TestIdentity, Message: msg})
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	for i := 0; i < 3*c.s.consensusMsgLimit.perPeer; i++ {
		msg := repeatTimeout(c.e, setup, 1)
		msg.Payload.(*TimeoutMessage).Sender = ValidatorIndex(4 + i)
		if answer := c.receive(envelope(msg), "b"); answer != consensusMsgInvalid {
			t.Fatalf("signer %d: answer %d, want %d", 4+i, answer, consensusMsgInvalid)
		}
	}
	for _, length := range []uint32{consensusMsgMaxQC + 1, consensusMsgMaxQC, ^uint32(0)} {
		env := envelope(repeatTimeout(c.e, setup, 1))
		binary.LittleEndian.PutUint32(env[consensusMsgKeyBytes:], length)
		if answer := c.receive(env, "b"); answer != consensusMsgInvalid {
			t.Fatalf("high QC length %d: answer %d, want %d", length, answer, consensusMsgInvalid)
		}
	}
	if n := limiterTotal(c.s); n != 0 {
		t.Fatalf("%d entries left behind, want 0", n)
	}
	if answer := c.receive(envelope(repeatTimeout(c.e, setup, 1)), "b"); answer != consensusMsgTaken {
		t.Fatalf("the true Timeout: answer %d, want taken", answer)
	}
	if got := consensusMsgPeerKeysFor(7); got != 28 {
		t.Fatalf("room for %d keys with 7 members, want 28", got)
	}
}

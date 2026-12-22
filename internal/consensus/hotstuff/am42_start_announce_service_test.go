// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 item 1 at the service wiring: the start announcement waits for a
// consensus-topic peer, runs only on a profile-1 journal start, and journals
// the Timeout before it is emitted.

package hotstuff

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// countingP2P is a transport whose consensus topic has peers subscribed.
type countingP2P struct {
	peers  atomic.Int32
	topics sync.Map // topics asked about
}

func (c *countingP2P) PublishToTopic(context.Context, string, []byte, ...pubsub.PubOpt) error {
	return nil
}

func (c *countingP2P) SubscribeToTopic(string, ...pubsub.SubOpt) (*pubsub.Subscription, error) {
	return nil, nil
}

func (c *countingP2P) Encoding() encoder.NetworkEncoding { return &encoder.SszNetworkEncoder{} }

func (c *countingP2P) TopicPeerCount(topic string) int {
	c.topics.Store(topic, true)
	return int(c.peers.Load())
}

// plainP2P cannot count topic peers.
type plainP2P struct{}

func (plainP2P) PublishToTopic(context.Context, string, []byte, ...pubsub.PubOpt) error { return nil }
func (plainP2P) SubscribeToTopic(string, ...pubsub.SubOpt) (*pubsub.Subscription, error) {
	return nil, nil
}
func (plainP2P) Encoding() encoder.NetworkEncoding { return &encoder.SszNetworkEncoder{} }

// orderJournal records, at each journalled Timeout of view, how many
// outputs had already been emitted.
type orderJournal struct {
	next VoteJournal
	view ViewNumber
	out  chan EngineOutput
	mu   sync.Mutex
	seen []int
}

func (j *orderJournal) JournalVote(st *ConsensusState) error {
	if st != nil && st.HighestTimeoutView >= j.view {
		j.mu.Lock()
		j.seen = append(j.seen, len(j.out))
		j.mu.Unlock()
	}
	return j.next.JournalVote(st)
}

// am42StartService is validator 0 on a service in follower view v, as after
// a start: profile 1 unless plain, a journal start unless noJournal.
func am42StartService(t *testing.T, transport P2PPublisher, profile1, journal bool) (*Service, *ConsensusEngine, chan EngineOutput, *orderJournal, ViewNumber) {
	t.Helper()
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	base, _ := newTestServiceWithDB(t, setup)
	s, e, out := e7aService(t, setup, base)
	if profile1 {
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(setup.vs)
	}
	e7aAdvance(t, e, v)
	drainOutputs(out)
	j := &orderJournal{next: s, view: v, out: out}
	e.SetVoteJournal(j)
	s.p2p = transport
	s.gossipTopic = "/n42/test/hotstuff_consensus"
	s.journalStart = journal
	s.ctx, s.cancel = context.WithCancel(context.Background())
	t.Cleanup(func() {
		s.cancel()
		s.wg.Wait()
	})
	return s, e, out, j, v
}

func am42Timeouts(out chan EngineOutput, wait time.Duration) int {
	n := 0
	deadline := time.After(wait)
	for {
		select {
		case o := <-out:
			if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
				n++
			}
		case <-deadline:
			return n
		}
	}
}

// No Timeout while the consensus topic has no peer; one, journalled first,
// once a peer subscribes.
func TestAM42StartAnnounceWaitsForTopicPeer(t *testing.T) {
	p := &countingP2P{}
	s, _, out, j, v := am42StartService(t, p, true, true)
	s.startAnnounceStartView()
	if n := am42Timeouts(out, 5*announceStartPoll); n != 0 {
		t.Fatalf("%d Timeouts with no consensus-topic peer", n)
	}
	want := s.gossipTopic + p.Encoding().ProtocolSuffix()
	if _, asked := p.topics.Load(want); !asked {
		t.Fatalf("peer count not asked for the consensus topic %q", want)
	}
	p.peers.Store(1)
	if n := am42Timeouts(out, 20*announceStartPoll); n != 1 {
		t.Fatalf("%d Timeouts after a peer subscribed, want 1", n)
	}
	j.mu.Lock()
	seen := append([]int(nil), j.seen...)
	j.mu.Unlock()
	if len(seen) == 0 || seen[0] != 0 {
		t.Fatalf("Timeout(%d) journalled after %v outputs, want before any", v, seen)
	}
}

// No announcement without a journal, off profile 1, or on a transport that
// cannot count topic peers.
func TestAM42StartAnnounceGates(t *testing.T) {
	for _, tc := range []struct {
		name              string
		transport         func() P2PPublisher
		profile1, journal bool
	}{
		{"no journal", func() P2PPublisher { p := &countingP2P{}; p.peers.Store(3); return p }, true, false},
		{"not profile 1", func() P2PPublisher { p := &countingP2P{}; p.peers.Store(3); return p }, false, true},
		{"no peer count", func() P2PPublisher { return plainP2P{} }, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, out, _, _ := am42StartService(t, tc.transport(), tc.profile1, tc.journal)
			s.startAnnounceStartView()
			if n := am42Timeouts(out, 5*announceStartPoll); n != 0 {
				t.Fatalf("%d Timeouts", n)
			}
		})
	}
}

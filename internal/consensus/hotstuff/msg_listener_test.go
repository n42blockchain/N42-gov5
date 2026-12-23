// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

func judgeAs(t *testing.T, n *loadNode, from peer.ID, msg *ConsensusMsg) (pubsub.ValidationResult, bool) {
	t.Helper()
	m := &pubsub.Message{Message: &pb.Message{Data: vtfGossip(t, msg)}, ReceivedFrom: from}
	r := n.validate(context.Background(), from, m)
	d, ok := m.ValidatorData.(*decodedGossip)
	return r, ok && !d.deliveredByRPC
}

// A Decide or PrepareQC must state its certificate's view and hash; the true
// one is taken whatever came before it.
func TestMadeUpEnvelopeKeepsNothingOut(t *testing.T) {
	for _, kind := range []ConsensusMsgType{MsgDecide, MsgPrepareQC} {
		for _, junk := range []int{0, 2} {
			setup := newTestSetup(t, 4)
			n := newLoadNode(t, setup, "member")
			mk := func(view ViewNumber, hash types.Hash, qc QuorumCertificate) *ConsensusMsg {
				if kind == MsgDecide {
					return &ConsensusMsg{Type: kind, Payload: &Decide{View: view, BlockHash: hash, CommitQC: qc}}
				}
				return &ConsensusMsg{Type: kind, Payload: &PrepareQCMsg{View: view, BlockHash: hash, QC: qc}}
			}
			cert := p1VoteQC
			if kind == MsgDecide {
				cert = p1CommitQC
			}
			old := cert(t, setup, p1TestIdentity, 3, types.Hash{0x03})
			for i := range junk {
				if r, _ := judgeAs(t, n, "stranger", mk(repeatView, types.Hash{0xbb, byte(i)}, old)); r != pubsub.ValidationReject {
					t.Errorf("kind %v made-up envelope %d: verdict %v, want Reject", kind, i, r)
				}
			}
			h := types.Hash{0x20}
			r, give := judgeAs(t, n, "member", mk(repeatView, h, cert(t, setup, p1TestIdentity, repeatView, h)))
			if r != pubsub.ValidationAccept || !give {
				t.Errorf("kind %v after %d made-up ones: the TRUE one: verdict %v, given to engine %v", kind, junk, r, give)
			}
		}
	}
}

// a copy of the true Proposal with a stale justify; the true justify rides as PrepareQC.
func TestStaleJustifyFirstStillOneVote(t *testing.T) {
	for _, changed := range []string{"none", "stale", "stale+prepare"} {
		setup := newTestSetup(t, 4)
		e, out, v := v131FollowerAt(t, setup, 8)
		s := vtfService(t, e)
		s.passed, s.checkCost, s.far = newPassedMessages(), newCheckBudget(nil, time.Now()), newFarMessages(nil)
		blk, parent := types.Hash{0x81}, types.Hash{0x82}
		justify := p1VoteQC(t, setup, p1TestIdentity, v-1, parent)
		genuine := p1Proposal(setup, p1TestIdentity, v, blk, justify, int(LeaderForView(v, setup.vs)))
		p1Event(t, e, EventBlockImported, parent, types.Hash{})
		take := func(what string, p *Proposal) (forward bool) {
			give, forward, err := s.judgeMessage(e, &ConsensusMsg{Type: MsgProposal, Payload: p}, "x", true)
			var eerr error
			if give {
				eerr = p1Deliver(e, MsgProposal, p)
			}
			t.Logf("%s: %s: give %v forward %v err %v engine %v", changed, what, give, forward, err, eerr)
			return forward
		}
		if changed != "none" {
			c := *genuine
			c.JustifyQC = p1VoteQC(t, setup, p1TestIdentity, v-4, types.Hash{0x79})
			if changed == "stale+prepare" {
				q := justify
				c.PrepareQC = &q
			}
			take("changed copy", &c)
		}
		if !take("genuine", genuine) {
			t.Errorf("%s: the genuine proposal is not passed on", changed)
		}
		if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: blk, ParentHash: parent, PrePersist: true, Executed: true}); err != nil {
			t.Fatal(err)
		}
		p1Event(t, e, EventBlockChecked, blk, parent)
		if votes := p1Votes(out, MsgVote); votes != 1 {
			t.Errorf("%s: %d votes, want 1", changed, votes)
		}
	}
}

// same for a NewView and for a Timeout.
func TestOldCertificateFirstStillPassed(t *testing.T) {
	setup := newTestSetup(t, 4)
	n := newLoadNode(t, setup, "member")
	view := repeatView + 1
	leader := LeaderForView(view, setup.vs)
	nv := func(tc *TimeoutCertificate) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: view, TimeoutCert: *tc, Leader: leader,
			Signature: setup.keys[leader].Sign(n.e.newViewSigningMessage(view)).Marshal()}}
	}
	r, _ := judgeAs(t, n, "stranger", nv(p1TestTC(t, setup, 3)))
	r2, give := judgeAs(t, n, "member", nv(p1TestTC(t, setup, repeatView)))
	if r2 != pubsub.ValidationAccept {
		t.Errorf("NewView: changed copy %v; the genuine one: verdict %v, engine %v", r, r2, give)
	}
	to := func(q ViewNumber) *ConsensusMsg {
		m := signedTimeout(n.e, setup, repeatView, 1, 1)
		m.HighQC = p1VoteQC(t, setup, p1TestIdentity, q, types.Hash{byte(q)})
		return &ConsensusMsg{Type: MsgTimeout, Payload: m}
	}
	// Certificates below this node's lock do not use up the three passings.
	lock := p1VoteQC(t, setup, p1TestIdentity, repeatView-2, types.Hash{0x18})
	n.e.mu.Lock()
	n.e.roundState.UpdateLockedQC(&lock)
	n.e.mu.Unlock()
	for q := ViewNumber(3); q < 8; q++ {
		judgeAs(t, n, "stranger", to(q))
	}
	if r, give := judgeAs(t, n, "member", to(repeatView-1)); r != pubsub.ValidationAccept {
		t.Errorf("Timeout: after five copies on old certificates the genuine one: verdict %v, engine %v", r, give)
	}
}

// Over a real gossipsub: a message that waits does not count as seen, so a
// member's copy of it is taken at once.
func TestHeldMessageIsNotSeen(t *testing.T) {
	for _, forged := range []int{0, 100, 215, 700} {
		setup := newTestSetup(t, 4)
		mn, err := mocknet.FullMeshLinked(3)
		if err != nil {
			t.Fatal(err)
		}
		hosts := mn.Hosts()
		debtor, member, victim := hosts[0], hosts[1], hosts[2]
		n := newLoadNode(t, setup, debtor.ID(), member.ID())
		for _, h := range []peer.ID{debtor.ID(), member.ID()} {
			if _, err := mn.ConnectPeers(h, victim.ID()); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		const topic = "/n42/test/consensus"
		var th [3]*pubsub.Topic
		var sub *pubsub.Subscription
		for i, h := range hosts {
			opts := []pubsub.Option{pubsub.WithPeerOutboundQueueSize(1024), pubsub.WithValidateQueueSize(1024), pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign), pubsub.WithNoAuthor(),
				pubsub.WithMessageIdFn(func(m *pb.Message) string { return string(m.Data) })}
			if i == 2 {
				opts = append(opts, pubsub.WithAppSpecificRpcInspector(func(from peer.ID, rpc *pubsub.RPC) error {
					var keep []*pb.Message
					for _, m := range rpc.Publish {
						if !n.s.takeConsensusMessage(from, m.Data) {
							keep = append(keep, m)
						}
					}
					rpc.Publish = keep
					return nil
				}))
			}
			ps, err := pubsub.NewGossipSub(ctx, h, opts...)
			if err != nil {
				t.Fatal(err)
			}
			if i == 2 {
				if err := ps.RegisterTopicValidator(topic, pubsub.ValidatorEx(n.validate), pubsub.WithValidatorConcurrency(consensusValidatorConcurrency)); err != nil {
					t.Fatal(err)
				}
			}
			if th[i], err = ps.Join(topic); err != nil {
				t.Fatal(err)
			}
			s, err := th[i].Subscribe()
			if err != nil {
				t.Fatal(err)
			}
			if i == 2 {
				sub = s
				n.s.p2p = topicPublisher{n.s.p2p, th[i]}
				n.s.startHeldLoops(topic, &encoder.SszNetworkEncoder{})
			}
		}
		time.Sleep(2500 * time.Millisecond)
		for i := range forged {
			f := vtfVote(setup, n.e, repeatView, 2, types.Hash{0x50, byte(i)})
			f.Payload.(*Vote).Signature = setup.keys[3].Sign([]byte{byte(i)}).Marshal()
			if err := th[0].Publish(ctx, vtfGossip(t, f)); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(200 * time.Millisecond)
		data := vtfGossip(t, vtfVote(setup, n.e, repeatView, 1, types.Hash{0x21}))
		start := time.Now()
		if err := th[0].Publish(ctx, data); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		if err := th[1].Publish(ctx, data); err != nil {
			t.Fatal(err)
		}
		wait, stop := context.WithTimeout(ctx, 5*time.Second)
		m, err := sub.Next(wait)
		stop()
		if err != nil {
			t.Errorf("%d forged before: the true vote, also brought by a member within budget, did not arrive in 5 s: %v", forged, err)
		} else if took := time.Since(start); took > 500*time.Millisecond {
			t.Errorf("%d forged before: the true vote, also brought by a member within budget after 200 ms, arrived after %v (from debtor=%v)", forged, took, m.ReceivedFrom == debtor.ID())
		}
		cancel()
		_ = mn.Close()
	}
}

// topicPublisher publishes into a real router's topic.
type topicPublisher struct {
	P2PPublisher
	topic *pubsub.Topic
}

func (p topicPublisher) PublishToTopic(ctx context.Context, _ string, data []byte, opts ...pubsub.PubOpt) error {
	return p.topic.Publish(ctx, data, opts...)
}

// Several RPCs of a thousand messages before any check began: the router gets
// one line's worth, the rest is held, the newest first and never too many.
func TestLineHoldsWhatOneRPCBringsTooMuch(t *testing.T) {
	s := &Service{checkCost: newCheckBudget([]peer.ID{"member"}, time.Now())}
	passed := 0
	for i := range 1000 {
		if !s.takeConsensusMessage("member", []byte{byte(i), byte(i >> 8)}) {
			passed++
		}
	}
	l, limit, _ := s.checkCost.line("member")
	if passed < int(limit) || passed > 3*int(limit) || len(l.held) != int(limit) {
		t.Errorf("%d passed, %d held, limit %d", passed, len(l.held), limit)
	}
	if m, ok := l.newest(); !ok || m.data[0] != byte(999&255) || m.data[1] != 999>>8 {
		t.Errorf("newest %v %v", m.data, ok)
	}
	big := make([]byte, 3<<20)
	for range 5 {
		l.hold(heldMessage{"member", big}, limit)
	}
	if l.bytes > heldBytes || len(l.held) != 2 {
		t.Errorf("%d bytes in %d messages held", l.bytes, len(l.held))
	}
}

// However many checks fail together, a relay is heard again after 2 s.
func TestDebtIsBounded(t *testing.T) {
	now := time.Now()
	b := newCheckBudget([]peer.ID{"relay"}, now)
	for range 128 {
		b.failed("relay", 30*time.Millisecond, now)
	}
	if d := b.due("relay", now); d != 2*time.Second {
		t.Errorf("the relay waits %v", d)
	}
}

// The router forgets a held message, so the line remembers the false ones.
func TestSameFalseBytesCostOneCheck(t *testing.T) {
	setup := newTestSetup(t, 4)
	n := newLoadNode(t, setup, "relay")
	f := vtfVote(setup, n.e, repeatView, 2, types.Hash{0x50})
	f.Payload.(*Vote).Signature = setup.keys[3].Sign([]byte{1}).Marshal()
	m := heldMessage{"relay", vtfGossip(t, f)}
	n.s.judgeHeld(m, "topic", &encoder.SszNetworkEncoder{})
	owed := n.s.checkCost.peers["relay"].left
	if owed >= checkBurst {
		t.Fatal("the first check was not charged")
	}
	for range 20 {
		n.s.judgeHeld(m, "topic", &encoder.SszNetworkEncoder{})
	}
	if left := n.s.checkCost.peers["relay"].left; left != owed {
		t.Errorf("repeats were checked again: %v, then %v", owed, left)
	}
}

// A true QC higher than the leader's justify raises the lock, and then the
// leader's proposal cannot be voted on. That is the lock rule and not the
// record of passed messages: the same QC in a PrepareQC message does the same
// as in a changed copy of the proposal.
func TestHigherJustifyFirst(t *testing.T) {
	for _, first := range []string{"nothing", "proposal", "prepareqc"} {
		setup := newTestSetup(t, 4)
		e, out, v := v131FollowerAt(t, setup, 8)
		s := vtfService(t, e)
		s.passed, s.checkCost, s.far = newPassedMessages(), newCheckBudget(nil, time.Now()), newFarMessages(nil)
		blk, parent := types.Hash{0x81}, types.Hash{0x82}
		genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-2, parent), int(LeaderForView(v, setup.vs)))
		higher := p1VoteQC(t, setup, p1TestIdentity, v-1, types.Hash{0x79})
		p1Event(t, e, EventBlockImported, parent, types.Hash{})
		before := e.lockHint.Load()
		take := func(msg *ConsensusMsg) (give, forward bool, eerr error) {
			give, forward, err := s.judgeMessage(e, msg, "x", true)
			if err != nil {
				t.Fatal(err)
			}
			if give {
				eerr = p1Deliver(e, msg.Type, msg.Payload)
			}
			return give, forward, eerr
		}
		switch first {
		case "proposal":
			c := *genuine
			c.JustifyQC = higher
			take(&ConsensusMsg{Type: MsgProposal, Payload: &c})
		case "prepareqc":
			take(&ConsensusMsg{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v - 1, BlockHash: higher.BlockHash, QC: higher}})
		}
		mid := e.lockHint.Load()
		give, forward, err := take(&ConsensusMsg{Type: MsgProposal, Payload: genuine})
		_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: blk, ParentHash: parent, PrePersist: true, Executed: true})
		p1Event(t, e, EventBlockChecked, blk, parent)
		want := 0
		if first == "nothing" {
			want = 1
		}
		if votes := p1Votes(out, MsgVote); votes != want || (mid == uint64(v-1)) != (want == 0) {
			t.Errorf("first %s: %d votes, lock %d then %d; the leader's copy: give %v, forward %v, engine %v",
				first, votes, before, mid, give, forward, err)
		}
	}
}

// Copies with older true justifies come before the leader's, rising, at a node
// whose lock is behind: it still votes, however many they are.
func TestOlderJustifiesFirstStillVoted(t *testing.T) {
	for _, copies := range []int{0, 3, 4, 6} {
		setup := newTestSetup(t, 4)
		e, out, v := v131FollowerAt(t, setup, 12)
		s := vtfService(t, e)
		s.passed, s.checkCost, s.far = newPassedMessages(), newCheckBudget(nil, time.Now()), newFarMessages(nil)
		blk, parent := types.Hash{0x81}, types.Hash{0x82}
		genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), int(LeaderForView(v, setup.vs)))
		p1Event(t, e, EventBlockImported, parent, types.Hash{})
		take := func(p *Proposal) {
			give, _, err := s.judgeMessage(e, &ConsensusMsg{Type: MsgProposal, Payload: p}, "x", true)
			if err != nil {
				t.Fatal(err)
			}
			if give {
				_ = p1Deliver(e, MsgProposal, p)
			}
		}
		for i := range copies {
			c, q := *genuine, v-1-ViewNumber(copies-i)
			c.JustifyQC = p1VoteQC(t, setup, p1TestIdentity, q, types.Hash{0x70, byte(q)})
			take(&c)
		}
		take(genuine)
		_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: blk, ParentHash: parent, PrePersist: true, Executed: true})
		p1Event(t, e, EventBlockChecked, blk, parent)
		if n := p1Votes(out, MsgVote); n != 1 {
			t.Errorf("%d older copies first: %d votes, want 1", copies, n)
		}
	}
}

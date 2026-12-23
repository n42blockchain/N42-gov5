// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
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

// However many checks fail together, a relay is heard again after 0.4 s.
func TestDebtIsBounded(t *testing.T) {
	now := time.Now()
	b := newCheckBudget([]peer.ID{"relay"}, now)
	for range 128 {
		b.failed("relay", 30*time.Millisecond, now)
	}
	if d := b.due("relay", now); d != 400*time.Millisecond {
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

// A Timeout for a view this node has left is never passed on, whatever copy of
// it came first, and the engine is given a copy with a higher certificate too.
func TestCopiesOfALateTimeout(t *testing.T) {
	for _, genuineFirst := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		n := newLoadNode(t, setup, "member")
		view := repeatView - 2
		genuine, other := signedTimeout(n.e, setup, view, 1, 1), signedTimeout(n.e, setup, view, 1, 1)
		other.HighQC = p1VoteQC(t, setup, p1TestIdentity, view-1, types.Hash{0x44})
		order := []*TimeoutMessage{other, genuine}
		if genuineFirst {
			order = []*TimeoutMessage{genuine, other}
		}
		for i, tm := range order {
			if r, _ := judgeAs(t, n, "member", &ConsensusMsg{Type: MsgTimeout, Payload: tm}); r != pubsub.ValidationIgnore {
				t.Errorf("genuine first %v, copy %d: verdict %v, want ignore", genuineFirst, i, r)
			}
		}
		var lock ViewNumber
		for range 200 {
			if lock = n.e.LockedQC().View; lock == view-1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if lock != view-1 {
			t.Errorf("genuine first %v: the lock is at %d, want the higher certificate's %d", genuineFirst, lock, view-1)
		}
	}
}

// Several copies of one signed message are checked at the same moment. In
// whatever order they are noted, the engine is given the one with the highest
// certificate, and no more than the limit are passed on.
func TestCopiesCheckedAtOnce(t *testing.T) {
	for _, typ := range []ConsensusMsgType{MsgProposal, MsgNewView, MsgTimeout} {
		limit := passedCopies
		if typ == MsgProposal {
			limit = passedJustifies
		}
		for round := range 200 {
			const lock, highest = ViewNumber(3), ViewNumber(9)
			p, now := newPassedMessages(), time.Now()
			var wg sync.WaitGroup
			var passed atomic.Int32
			var got atomic.Bool
			for own := lock; own <= highest; own++ { // the first is equal to the lock
				wg.Add(1)
				go func() {
					defer wg.Done()
					n := passedName(typ, 20, 1, own, 0)
					n.ownHash = types.Hash{byte(own)}
					if p.known(n, lock, now) {
						return
					}
					r := p.note(n, lock, true, now)
					if r.forward {
						passed.Add(1)
					}
					if own == highest && r.engine {
						got.Store(true)
					}
				}()
			}
			wg.Wait()
			if !got.Load() || int(passed.Load()) > limit {
				t.Fatalf("type %d, round %d: highest given to the engine %v, %d passed on, limit %d", typ, round, got.Load(), passed.Load(), limit)
			}
		}
	}
}

// The high QC of a second copy of a Timeout raises the lock, also when the
// first copy had one equal to the lock and the signature is collected already.
func TestSecondCopyOfATimeoutRaisesTheLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	n := newRepeatNode(t, setup, 0, "n")
	lock := p1VoteQC(t, setup, p1TestIdentity, repeatView-5, types.Hash{0x18})
	n.e.mu.Lock()
	n.e.roundState.UpdateLockedQC(&lock)
	n.e.mu.Unlock()
	for _, q := range []ViewNumber{repeatView - 5, repeatView - 4, repeatView - 3, repeatView - 2, repeatView - 1} {
		m := signedTimeout(n.e, setup, repeatView, 1, 1)
		if m.HighQC = lock; q != lock.View {
			m.HighQC = p1VoteQC(t, setup, p1TestIdentity, q, types.Hash{byte(q)})
		}
		give, _, err := n.s.judgeMessage(n.e, &ConsensusMsg{Type: MsgTimeout, Payload: m}, "x", true)
		if err != nil || !give {
			t.Fatalf("high QC %d: given to the engine %v, %v", q, give, err)
		}
		if err := p1Deliver(n.e, MsgTimeout, m); err != nil {
			t.Fatal(err)
		}
		if got := n.e.LockedQC().View; got != q {
			t.Errorf("after the copy with high QC %d the lock is at %d", q, got)
		}
	}
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	if c := n.e.timeoutCollector.TimeoutCount(); c != 1 {
		t.Errorf("%d Timeouts collected, want 1", c)
	}
}

// The same for a Timeout of a later view, which waits until that view is
// entered: the copy with the higher high QC is the one kept.
func TestKeptTimeoutTakesTheHigherHighQC(t *testing.T) {
	setup := newTestSetup(t, 4)
	n := newRepeatNode(t, setup, 0, "n")
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	for _, c := range []struct{ q, kept ViewNumber }{{repeatView - 3, repeatView - 3}, {repeatView - 1, repeatView - 1}, {repeatView - 2, repeatView - 1}} {
		m := signedTimeout(n.e, setup, repeatView+1, 1, 1)
		m.HighQC = p1VoteQC(t, setup, p1TestIdentity, c.q, types.Hash{byte(c.q)})
		if err := n.e.processTimeout(m); err != nil {
			t.Fatal(err)
		}
		if k := n.e.futureTimeouts[m.Sender]; k == nil || k.HighQC.View != c.kept {
			t.Fatalf("after the copy with high QC %d: kept %+v, want high QC %d", c.q, k, c.kept)
		}
	}
}

// A second copy whose high QC is not valid changes nothing, and one whose view
// entry cannot be written is tried again.
func TestSecondCopyIsTakenOnlyWhole(t *testing.T) {
	setup := newTestSetup(t, 4)
	n := newRepeatNode(t, setup, 0, "n")
	j := &switchJournal{}
	n.e.SetVoteJournal(j)
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	copyWith := func(q ViewNumber) *TimeoutMessage {
		m := signedTimeout(n.e, setup, repeatView, 1, 1)
		m.HighQC = p1VoteQC(t, setup, p1TestIdentity, q, types.Hash{byte(q)})
		return m
	}
	if err := n.e.processTimeout(copyWith(repeatView - 3)); err != nil {
		t.Fatal(err)
	}
	unchanged := func(what string) {
		t.Helper()
		if lock, q := n.e.roundState.LockedQC().View, n.e.timeoutCollector.highQCView(1); lock != repeatView-3 || q != repeatView-3 {
			t.Fatalf("%s: lock %d, collected high QC %d, want both %d", what, lock, q, repeatView-3)
		}
	}
	bad := copyWith(repeatView - 1)
	bad.HighQC.BlockHash = types.Hash{0xbd}
	if err := n.e.processTimeout(bad); err == nil {
		t.Fatal("a false high QC was taken")
	}
	unchanged("false high QC")
	j.fail = true
	if err := n.e.processTimeout(copyWith(repeatView + 1)); err == nil {
		t.Fatal("the view was entered without a record")
	}
	unchanged("record not written")
	j.fail = false
	if err := n.e.processTimeout(copyWith(repeatView + 1)); err != nil {
		t.Fatal(err)
	}
	if v := n.e.roundState.CurrentView(); v <= repeatView+1 {
		t.Fatalf("the copy was not tried again: view %d", v)
	}
}

// A copy that a direct road brought first does not keep gossip from passing
// the message on, once per certificate and within the limit.
func TestDirectCopyFirstThenGossip(t *testing.T) {
	for _, typ := range []ConsensusMsgType{MsgProposal, MsgNewView, MsgTimeout} {
		p, now := newPassedMessages(), time.Now()
		for own := ViewNumber(4); own <= 7; own++ {
			p.note(passedName(typ, 20, 1, own, 0), 3, false, now)
		}
		n := passedName(typ, 20, 1, 7, 0)
		if p.known(n, 3, now) || !p.note(n, 3, true, now).forward {
			t.Errorf("type %d: the gossip copy is not passed on", typ)
		}
		if !p.known(n, 3, now) {
			t.Errorf("type %d: the gossip copy is passed on twice", typ)
		}
	}
}

// Five Timeouts of seven members: the TC carries the highest high QC given for
// any of them.
func TestTimeoutCertificateCarriesTheHighestCopy(t *testing.T) {
	setup := newTestSetup(t, 7)
	n := newRepeatNode(t, setup, 0, "n")
	timeout := func(signer int, q ViewNumber) *TimeoutMessage {
		m := signedTimeout(n.e, setup, repeatView, signer, signer)
		m.HighQC = p1QC(t, setup.keys, setup.vs, q, types.Hash{byte(q)}, H2V4VoteSigningMessage(p1TestIdentity, q, types.Hash{byte(q)}), 0, 1, 2, 3, 4)
		return m
	}
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	collect := func(signer int, q ViewNumber) {
		if err := n.e.processTimeout(timeout(signer, q)); err != nil {
			t.Fatalf("signer %d, high QC %d: %v", signer, q, err)
		}
	}
	const old, high = repeatView - 4, repeatView - 1
	collect(1, old)
	collect(1, high)
	collector := n.e.timeoutCollector
	for _, signer := range []int{2, 3, 4, 5} {
		m := timeout(signer, old)
		sig, err := bls.SignatureFromBytes(m.Signature)
		if err != nil {
			t.Fatal(err)
		}
		if err := collector.addVerifiedTimeoutBytes(m.Sender, sig, m.Signature, m.HighQC); err != nil {
			t.Fatal(err)
		}
	}
	tc, err := collector.BuildTCWithMessagesStrict(n.e.validatorSet(), n.e.timeoutSigningMessage(repeatView), n.e.verifyQCAnyDomain)
	if err != nil {
		t.Fatal(err)
	}
	if tc.HighQC.View != high {
		t.Errorf("the TC's high QC is at view %d, want %d", tc.HighQC.View, high)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// nameNode is a profile-1 member with the roads of consensus messages.
type nameNode struct {
	*repeatNode
	t     *testing.T
	setup *testSetup
	late  chan lateGossip
	take  func(context.Context, *pubsub.Message) pubsub.ValidationResult
}

func newNameNode(t *testing.T, view ViewNumber, tenure uint64) *nameNode {
	t.Helper()
	setup := newTestSetup(t, 4)
	n := &nameNode{repeatNode: newRepeatNode(t, setup, 0, "n"), t: t, setup: setup, late: make(chan lateGossip, 16)}
	n.e.leaderTenure = tenure
	n.enter(view)
	val := n.s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, n.late)
	n.take = func(ctx context.Context, m *pubsub.Message) pubsub.ValidationResult { return val(ctx, "peer", m) }
	return n
}

func (n *nameNode) enter(view ViewNumber) {
	n.t.Helper()
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	if err := n.e.advanceToView(view); err != nil {
		n.t.Fatal(err)
	}
}

// gossip gives msg to the node as the router does.
func (n *nameNode) gossip(typ ConsensusMsgType, payload any) pubsub.ValidationResult {
	msg := &ConsensusMsg{Type: typ, Payload: payload}
	m := vtfPubsubMsg(vtfGossip(n.t, msg), false)
	r := n.take(context.Background(), m)
	if d, ok := m.ValidatorData.(*decodedGossip); ok && r == pubsub.ValidationAccept && !d.deliveredByRPC {
		_ = n.s.processConsensusMsg(d.msg, "peer", time.Time{}, time.Time{}, "gossip")
	}
	for len(n.late) > 0 {
		g := <-n.late
		_ = n.s.processConsensusMsg(g.msg, g.from, time.Time{}, time.Time{}, "gossip")
	}
	return r
}

func (n *nameNode) propose(view ViewNumber, hash types.Hash) *Proposal {
	return eqProposal(n.e, n.setup, view, hash)
}

// wantCert checks that hash is named, and whether by a certificate.
func (n *nameNode) wantCert(what string, hash types.Hash, certified bool) {
	n.t.Helper()
	n.want(what, hash, true)
	if got := n.s.CertifiedBlock(hash); got != certified {
		n.t.Fatalf("%s: certified %v, want %v", what, got, certified)
	}
}

func (n *nameNode) want(what string, hash types.Hash, named bool) {
	n.t.Helper()
	if got := n.s.NamedBlock(hash); got != named {
		n.t.Fatalf("%s: named %v, want %v", what, got, named)
	}
}

const nameView = repeatView + 8 - repeatView%8 // the first view of a tenure of 8

// The first proposal of a view names its block, a later one does not; a certificate names the block of the second.
func TestSecondProposalNamesNothing(t *testing.T) {
	n := newNameNode(t, nameView, 8)
	for i := byte(1); i <= 5; i++ {
		n.gossip(MsgProposal, n.propose(nameView, types.Hash{i}))
	}
	n.want("the first", types.Hash{1}, true)
	for i := byte(2); i <= 5; i++ {
		n.want("a later one", types.Hash{i}, false)
	}
	n.gossip(MsgPrepareQC, &PrepareQCMsg{View: nameView, BlockHash: types.Hash{2},
		QC: p1VoteQC(t, n.setup, p1TestIdentity, nameView, types.Hash{2})})
	n.want("the certified one", types.Hash{2}, true)
}

// A proposal whose signature is false, or whose signer does not lead the view,
// names nothing and does not stand in the way of the true one.
func TestFalseProposalNamesNothing(t *testing.T) {
	for _, view := range []ViewNumber{nameView, nameView + 9, nameView - 1} {
		n := newNameNode(t, nameView, 8)
		forged := n.propose(view, types.Hash{1})
		forged.Signature = n.propose(view, types.Hash{9}).Signature
		n.gossip(MsgProposal, forged)
		n.want("false signature", types.Hash{1}, false)

		stranger := n.propose(view, types.Hash{2})
		stranger.Proposer = (stranger.Proposer + 1) % 4
		stranger.Signature = n.setup.keys[stranger.Proposer].Sign(n.e.proposalSigningMessage(view, types.Hash{2})).Marshal()
		n.gossip(MsgProposal, stranger)
		n.want("not the leader", types.Hash{2}, false)

		n.gossip(MsgProposal, n.propose(view, types.Hash{3}))
		n.want("the true one", types.Hash{3}, true)
	}
}

// A proposal for a near later view names its block while it is held; one
// for a view beyond E does so when the view has become near.
func TestHeldProposalNamesItsBlock(t *testing.T) {
	n := newNameNode(t, nameView, 8)
	if first, last := n.s.NearViews(); first != nameView || last != nameView+15 {
		t.Fatalf("near is %d..%d", first, last)
	}
	n.gossip(MsgProposal, n.propose(nameView+15, types.Hash{1}))
	n.gossip(MsgProposal, n.propose(nameView+15, types.Hash{2}))
	n.gossip(MsgProposal, n.propose(nameView+16, types.Hash{3}))
	if n.e.CurrentView() != nameView {
		t.Fatal("the view moved")
	}
	n.want("in the last near view", types.Hash{1}, true)
	n.want("a second one held", types.Hash{2}, false)
	n.want("beyond E", types.Hash{3}, false)
	n.enter(nameView + 8)
	n.want("near by now", types.Hash{3}, true)
}

// A certificate names its block wherever it stands in a message.
func TestCertificatesNameBlocks(t *testing.T) {
	const v = nameView
	h := func(i byte) types.Hash { return types.Hash{0xc0, i} }
	for name, c := range map[string]struct {
		hash types.Hash
		send func(n *nameNode)
	}{
		"justify": {h(1), func(n *nameNode) {
			p := n.propose(v, types.Hash{1})
			p.JustifyQC = p1VoteQC(t, n.setup, p1TestIdentity, v-1, h(1))
			n.gossip(MsgProposal, p)
		}},
		"prepare QC of a proposal": {h(2), func(n *nameNode) {
			p := n.propose(v, types.Hash{1})
			qc := p1VoteQC(t, n.setup, p1TestIdentity, v-1, h(2))
			p.PrepareQC = &qc
			n.gossip(MsgProposal, p)
		}},
		"decide": {h(3), func(n *nameNode) {
			n.gossip(MsgDecide, &Decide{View: v, BlockHash: h(3), CommitQC: p1CommitQC(t, n.setup, p1TestIdentity, v, h(3))})
		}},
		"high QC of a timeout": {h(4), func(n *nameNode) {
			tm := signedTimeout(n.e, n.setup, v, 1, 1)
			tm.HighQC = p1VoteQC(t, n.setup, p1TestIdentity, v-1, h(4))
			n.gossip(MsgTimeout, tm)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNameNode(t, v, 8)
			n.want("before", c.hash, false)
			c.send(n)
			n.wantCert("after", c.hash, true)
		})
	}
	n := newNameNode(t, v, 8)
	bad := p1CommitQC(t, n.setup, p1TestIdentity, v, h(5))
	bad.BlockHash = h(6)
	n.gossip(MsgDecide, &Decide{View: v, BlockHash: h(6), CommitQC: bad})
	n.want("a false certificate", h(6), false)
}

// The journal names blocks at a start. A block this member voted for in the
// first round is named as by its proposal, the others as by a certificate.
func TestJournalNamesBlocks(t *testing.T) {
	n := newNameNode(t, nameView, 8)
	lock := p1VoteQC(t, n.setup, p1TestIdentity, nameView-1, types.Hash{5})
	committed := p1CommitQC(t, n.setup, p1TestIdentity, nameView-2, types.Hash{6})
	n.e.RestoreState(nameView, lock, committed, 0)
	n.e.RestoreVoteCommitments(nameView, types.Hash{7}, nameView-1, types.Hash{8})
	n.wantCert("lock", types.Hash{5}, true)
	n.wantCert("committed", types.Hash{6}, true)
	n.wantCert("voted", types.Hash{7}, false)
	n.wantCert("commit voted", types.Hash{8}, true)
}

// A proposal names its block without a certificate; a certificate that comes
// later raises the name, and the sync layer is told.
func TestCertificateRaisesAName(t *testing.T) {
	n := newNameNode(t, nameView, 8)
	h := types.Hash{1}
	n.gossip(MsgProposal, n.propose(nameView, h))
	n.wantCert("proposed", h, false)
	for len(n.e.named.wake) > 0 {
		<-n.e.named.wake
	}
	n.gossip(MsgPrepareQC, &PrepareQCMsg{View: nameView, BlockHash: h, QC: p1VoteQC(t, n.setup, p1TestIdentity, nameView, h)})
	n.wantCert("certified", h, true)
	if len(n.e.named.wake) == 0 {
		t.Fatal("the sync layer is not told")
	}
}

// The justify certificate of a proposal names the parent when the proposal is
// taken in: for this view, for a later one, where it is held, and for a block
// that is proposed again.
func TestJustifyNamesTheParent(t *testing.T) {
	for _, view := range []ViewNumber{nameView, nameView + 5, nameView + 40} {
		n := newNameNode(t, nameView, 8)
		parent, blk := types.Hash{0xa1}, types.Hash{0xa2}
		p := n.propose(view, blk)
		p.JustifyQC = p1VoteQC(t, n.setup, p1TestIdentity, nameView-3, parent)
		n.gossip(MsgProposal, p)
		n.wantCert("the parent", parent, true)
		n.want("the block", blk, view <= nameView+15)
	}
}

// A certificate that the cache answers names its block again.
func TestCachedCertificateNamesAgain(t *testing.T) {
	n := newNameNode(t, nameView, 8)
	h := types.Hash{0xb1}
	vote := p1VoteQC(t, n.setup, p1TestIdentity, nameView-1, h)
	commit := p1CommitQC(t, n.setup, p1TestIdentity, nameView-1, h)
	for name, check := range map[string]func() error{
		"vote":       func() error { return n.e.verifyQCWithSet(&vote, n.setup.vs) },
		"commit":     func() error { return n.e.verifyCommitQCWithSet(&commit, n.setup.vs) },
		"any domain": func() error { return n.e.verifyQCAnyDomainWithSet(&commit, n.setup.vs) },
		"embedded":   func() error { return n.e.verifyEmbeddedQC(&vote) },
	} {
		for range 2 {
			n.e.named.mu.Lock()
			clear(n.e.named.certified)
			n.e.named.mu.Unlock()
			if err := check(); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			n.wantCert(name, h, true)
		}
	}
}

// A held proposal that the buffer does not keep names nothing; the one that is
// kept does.
func TestOnlyAKeptProposalNames(t *testing.T) {
	n := newNameNode(t, nameView, 8)
	lock := p1VoteQC(t, n.setup, p1TestIdentity, nameView-1, types.Hash{5})
	n.e.RestoreState(nameView, lock, p1CommitQC(t, n.setup, p1TestIdentity, nameView-2, types.Hash{6}), 0)
	below := n.propose(nameView+1, types.Hash{1}) // its justify is below the lock
	n.gossip(MsgProposal, below)
	if len(n.e.futureMsgBuffer) != 0 {
		t.Fatal("setup: the proposal was kept")
	}
	n.want("not kept", types.Hash{1}, false)
	kept := n.propose(nameView+1, types.Hash{2})
	kept.JustifyQC = lock
	n.gossip(MsgProposal, kept)
	n.want("kept", types.Hash{2}, true)
}

// Each record is bounded, the lowest view goes first, and neither kind takes
// room from the other.
func TestNamedBlocksBounded(t *testing.T) {
	r := newNamedBlocks()
	hash := func(kind byte, v uint64) types.Hash { return types.Hash{kind, byte(v), byte(v >> 8), byte(v >> 16)} }
	r.add(hash(9, 1), 1, true)
	for v := uint64(1); v < 5000; v++ {
		r.addProposal(v, hash(1, v), v)
	}
	if _, certified := r.has(hash(9, 1)); !certified {
		t.Fatal("proposals pushed a certificate's name out")
	}
	for v := uint64(1); v < 5000; v++ {
		r.add(hash(2, v), v, true)
	}
	if len(r.proposed) != maxNamedBlocks || len(r.certified) != maxNamedBlocks {
		t.Fatalf("%d and %d names", len(r.proposed), len(r.certified))
	}
	for kind := byte(1); kind <= 2; kind++ {
		newest, _ := r.has(hash(kind, 4999))
		oldest, _ := r.has(hash(kind, 1))
		if !newest || oldest {
			t.Fatalf("kind %d: newest %v, oldest %v", kind, newest, oldest)
		}
	}
	r.add(hash(3, 1), 1, true)
	if named, _ := r.has(hash(3, 1)); named {
		t.Fatal("old history took the place of a newer name")
	}
	if len(r.first) > lateNameWindow+1 {
		t.Fatalf("%d first proposals", len(r.first))
	}
}

// The sync layer is told of names and views without e.mu held.
func TestWatchNamedBlocks(t *testing.T) {
	n := newNameNode(t, nameView, 8)
	seen := make(chan struct{}, 100)
	if !n.s.WatchNamedBlocks(func() {
		n.e.CurrentView() // takes e.mu
		seen <- struct{}{}
	}) {
		t.Fatal("not watched")
	}
	told := func(what string) {
		t.Helper()
		select {
		case <-seen:
		case <-time.After(5 * time.Second):
			t.Fatalf("not told of %s", what)
		}
		time.Sleep(20 * time.Millisecond)
		for len(seen) > 0 {
			<-seen
		}
	}
	told("the start")
	n.gossip(MsgProposal, n.propose(nameView, types.Hash{1}))
	told("a proposal")
	n.enter(nameView + 1)
	told("a view")
	n.s.cancel()
	n.s.wg.Wait()
}

// Off profile 1 nothing is recorded.
func TestNoNamesOffProfile1(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	deliverProposal(t, e, eqProposal(e, setup, 1, types.Hash{1}))
	e.RestoreVoteCommitments(1, types.Hash{2}, 1, types.Hash{3})
	if n := len(e.named.proposed) + len(e.named.certified); n != 0 {
		t.Fatalf("%d names", n)
	}
}

// The seal check needs neither the parent nor the engine's lock.
func TestCheckBlockSeal(t *testing.T) {
	f := newP1Fixture(t)
	s := &Service{engine: f.hs}
	good := f.seal(f.child(f.genesis, 1, nil))
	orphan := f.seal(f.child(good, 2, nil))
	if err := s.CheckBlockSeal(good); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckBlockSeal(orphan); err != nil {
		t.Fatalf("unknown parent: %v", err)
	}
	if err := s.CheckBlockSeal(f.sealBy(f.child(f.genesis, 1, nil), 2)); err == nil {
		t.Fatal("another member's seal was accepted")
	}
	if err := s.CheckBlockSeal(f.child(f.genesis, 1, nil)); err == nil {
		t.Fatal("an unsealed header was accepted")
	}
}

// Names are recorded in every state of the engine.
func TestNamesInEveryEngineState(t *testing.T) {
	for state, set := range map[string]func(s *Service, e *ConsensusEngine){
		"member":     func(*Service, *ConsensusEngine) {},
		"abstaining": func(_ *Service, e *ConsensusEngine) { e.floorPending = true },
		"outside":    func(_ *Service, e *ConsensusEngine) { e.myIndex, e.removed = NonMemberIndex, true },
		"catching up": func(s *Service, _ *ConsensusEngine) {
			f := new(rangeModeFetcher)
			f.behind.Store(1000)
			f.inRange.Store(true)
			s.blockFetcher = f
		},
	} {
		t.Run(state, func(t *testing.T) {
			n := newNameNode(t, nameView, 8)
			n.e.mu.Lock()
			set(n.s, n.e)
			n.e.mu.Unlock()
			if !n.s.WatchNamedBlocks(func() {}) {
				t.Fatal("no notice")
			}
			if first, last := n.s.NearViews(); first != nameView || last != nameView+15 {
				t.Fatalf("near is %d..%d", first, last)
			}
			parent := types.Hash{0xa1}
			p := n.propose(nameView, types.Hash{0xa2})
			p.JustifyQC = p1VoteQC(t, n.setup, p1TestIdentity, nameView-1, parent)
			n.gossip(MsgProposal, p)
			n.wantCert("the parent", parent, true)
			n.wantCert("the block", types.Hash{0xa2}, false)
			n.s.cancel()
			n.s.wg.Wait()
		})
	}
}

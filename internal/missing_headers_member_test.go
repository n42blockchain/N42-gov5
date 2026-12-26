// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang/snappy"
	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/sync"
	"github.com/n42blockchain/N42/lib/kv"
)

// voteNet is the consensus side of the network. It keeps the blocks this member's
// votes of both rounds name.
type voteNet struct {
	*fetchNet
	votes chan types.Hash
}

func (n voteNet) PublishToTopic(_ context.Context, _ string, data []byte, _ ...pubsub.PubOpt) error {
	wire, err := snappy.Decode(nil, data)
	if err != nil {
		return err
	}
	if msg, err := hotstuff.DecodeConsensusMsg(wire); err == nil {
		switch vote := msg.Payload.(type) {
		case *hotstuff.Vote:
			n.votes <- vote.BlockHash
		case *hotstuff.CommitVote:
			n.votes <- vote.BlockHash
		}
	}
	return nil
}

// chainCommitter commits on the chain and builds nothing.
type chainCommitter struct{ *internal.BlockChain }

func (chainCommitter) TriggerBlockProduction(types.Hash) {}

const memberTop, memberMissing = 321, 20

// member is a whole member whose chain lost one header below its committed head: chain,
// sync service, consensus service and engine are the node's, connected as Node.Start
// connects them. A peer has all blocks.
type member struct {
	t    *testing.T
	c    *internal.MemberChain
	bc   *internal.BlockChain
	sync *sync.Service
	svc  *hotstuff.Service
	e    *hotstuff.ConsensusEngine
	peer *servingPeer
	net  voteNet
	lost types.Hash // the block named by the commit
	dir  string     // of the durable halt
}

func startMember(t *testing.T, c *internal.MemberChain, indexOnly, hold bool) *member {
	t.Helper()
	return startMemberOn(t, c, internal.MissingHeaders{
		Gaps: []uint64{memberMissing}, NoRow: true, IndexOnly: indexOnly, Committed: memberTop,
	}, c.Blocks[memberMissing-1], hold)
}

// startMemberOn starts a member whose vote record names no commit, since most tests give
// lower blocks commits of later views.
func startMemberOn(t *testing.T, c *internal.MemberChain, miss internal.MissingHeaders, named *block.Block, hold bool, early ...func(m *member)) *member {
	t.Helper()
	return startMemberFrom(t, c, miss, named, hold, hotstuff.GenesisQC(), early...)
}

// startMemberFrom starts a member with a vote record that is locked on and committed at last.
// It runs early after the start, before the sync service knows the consensus service:
// Node.Start connects them in this order.
func startMemberFrom(t *testing.T, c *internal.MemberChain, miss internal.MissingHeaders, named *block.Block, hold bool, last hotstuff.QuorumCertificate, early ...func(m *member)) *member {
	t.Helper()
	byHash := map[types.Hash]*block.Block{c.Next.Hash(): c.Next, named.Hash(): named}
	for _, b := range c.Blocks {
		byHash[b.Hash()] = b
	}
	bc, db, hs := c.Open(t, miss)
	s, peer := fetchService(t, bc, byHash)
	m := &member{t: t, c: c, bc: bc, sync: s, peer: peer, lost: named.Hash(), dir: t.TempDir()}
	hs.SetDataDir(m.dir)
	m.net = voteNet{peer.net, make(chan types.Hash, 64)}
	peer.hold(m.lost, hold)

	hs.SetCommittedChain(hotstuff.NewDBCommittedChain(context.Background(), db))
	m.svc = hotstuff.NewService(hs, m.net, db, "/consensus", "/direct")
	m.svc.SetH2V4Identity(c.Identity)
	if err := m.svc.ConfigureVoteStore(filepath.Join(t.TempDir(), "votes"), c.Identity.GenesisHash, false); err != nil {
		t.Fatal(err)
	}
	// The member's vote record: it signed up to the view after the last block.
	n := uint64(len(c.Blocks))
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return hotstuff.SaveConsensusState(tx, &hotstuff.ConsensusState{View: n + 1, LockedQC: last, LastCommittedQC: last, HighestTimeoutView: n + 1})
	}); err != nil {
		t.Fatal(err)
	}
	m.svc.SetBlockProducer(chainCommitter{bc})
	m.svc.SetCommitQCSource(s.RequestTipCommitQCs, s.CatchUpToCommitted, fetchForCommittedHead(s))
	bc.SetUnwoundHook(m.svc.NotifyBlocksUnwound)
	bc.SetExecuteGate(m.svc.MayExecuteBlock)
	m.svc.SetBlockFetcher(s)
	if err := m.svc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.svc.Stop)
	for _, f := range early {
		f(m)
	}
	s.SetBlockImportNotifier(m.svc)
	bc.SetExecutedHook(m.svc.NotifyBlockExecuted)
	m.e = hs.Engine()
	return m
}

func (m *member) deliver(typ hotstuff.ConsensusMsgType, msg any) {
	m.t.Helper()
	if err := m.e.ProcessEvent(hotstuff.ConsensusEvent{Type: hotstuff.EventMessage, Msg: hotstuff.ConsensusMsg{Type: typ, Payload: msg}}); err != nil {
		m.t.Fatal(err)
	}
}

// propose delivers p to the member, which enters its view by the Timeout of the view before.
func (m *member) propose(b *block.Block, p *hotstuff.Proposal) {
	m.t.Helper()
	m.deliver(hotstuff.MsgTimeout, m.c.TimeoutOn(uint64(p.View)-1, b))
	m.deliver(hotstuff.MsgProposal, p)
}

// commitLost names the lost block in the highest commit of all, so the votes wait until it
// has a place.
func (m *member) commitLost() { m.commitLostIn(memberTop + 1) }

func (m *member) commitLostIn(view uint64) {
	m.t.Helper()
	m.deliver(hotstuff.MsgDecide, &hotstuff.Decide{View: view, BlockHash: m.lost, CommitQC: *m.c.CommitQC(view, m.lost)})
}

func (m *member) needs() bool {
	m.t.Helper()
	_, need, err := m.e.WaitsForCommit()
	if err != nil {
		m.t.Fatal(err)
	}
	return len(need) > 0
}

// voteLeaves waits for the member's vote for Next.
func (m *member) voteLeaves() {
	m.t.Helper()
	select {
	case h := <-m.net.votes:
		if h != m.c.Next.Hash() {
			m.t.Fatalf("a vote for %x", h)
		}
	case <-time.After(10 * time.Second):
		m.t.Fatal("no vote")
	}
}

type heads struct {
	applied, committed         uint64
	appliedHash, committedHash types.Hash
}

func (m *member) heads() (h heads) {
	m.t.Helper()
	var ok bool
	var err error
	h.applied, h.appliedHash = m.bc.AppliedHeadForTest()
	if h.committed, h.committedHash, ok, err = m.bc.HotStuffCommittedHead(); err != nil || !ok {
		m.t.Fatalf("committed head: %v %v", ok, err)
	}
	return h
}

func eachDamage(t *testing.T, f func(t *testing.T, c *internal.MemberChain, indexOnly bool)) {
	c := internal.NewMemberChain(t, memberTop)
	t.Run("header record gone", func(t *testing.T) { f(t, c, false) })
	t.Run("hash -> number gone", func(t *testing.T) { f(t, c, true) })
}

// A verified commit is the lost block. Without its header no vote leaves. The header comes from
// the peer, the wait ends and the fetch stops, the applied head stays, and there is no fork
// alarm. No block can get a vote then: the views of this commit and of the blocks above it do
// not fit. The vote after a wait is in TestMemberAsksBeforeItsHeadersAreTaken and
// TestHighestCommitHoldsVotesOverStarts.
func TestMemberWithAMissingHeaderWaitsForIt(t *testing.T) {
	eachDamage(t, func(t *testing.T, c *internal.MemberChain, indexOnly bool) {
		c = c.Later()
		m := startMember(t, c, indexOnly, true)
		alarms := internal.ForkAlarmsForTest()
		m.commitLost()
		waitUntil(t, "the header is asked for", func() bool { return m.needs() && m.peer.requests(m.lost) > 0 })
		m.propose(c.Next, c.Propose())
		waitUntil(t, "the proposed block is executed", func() bool { return m.bc.HasAppliedBlock(c.Next.Hash(), memberTop+1) })
		select {
		case h := <-m.net.votes:
			t.Fatalf("a vote for %x while the commit has no place", h)
		case <-time.After(500 * time.Millisecond):
		}
		m.peer.hold(m.lost, false)
		waitUntil(t, "nothing is missing any more", func() bool { return !m.needs() })
		time.Sleep(500 * time.Millisecond) // the round that ended the wait may still send its request
		asked := m.peer.requests(m.lost)
		time.Sleep(4500 * time.Millisecond) // two more rounds
		if n := m.peer.requests(m.lost) - asked; n != 0 {
			t.Errorf("%d more requests", n)
		}
		if n := internal.ForkAlarmsForTest() - alarms; n != 0 {
			t.Errorf("%d fork alarms", n)
		}
		if num, h := m.bc.AppliedHeadForTest(); num != memberTop+1 || h != c.Next.Hash() {
			t.Errorf("applied head %d %x", num, h)
		}
		if m.svc.SafetyHalted() {
			t.Error("halted")
		}
	})
}

// The same with a peer that answers every fetch at once: also the catch-up to the commit
// raises no fork alarm.
func TestCommitWithAMissingHeaderRaisesNoAlarm(t *testing.T) {
	eachDamage(t, func(t *testing.T, c *internal.MemberChain, indexOnly bool) {
		c = c.Later()
		m := startMember(t, c, indexOnly, false)
		alarms, before := internal.ForkAlarmsForTest(), m.heads()
		m.commitLost()
		waitUntil(t, "the header is taken", func() bool { return m.peer.requests(m.lost) > 0 && !m.needs() })
		m.sync.CatchUpToHash(m.lost)
		time.Sleep(2500 * time.Millisecond) // past the interval of one hash
		m.sync.CatchUpToHash(m.lost)
		time.Sleep(500 * time.Millisecond)
		if h := m.heads(); h != before {
			t.Errorf("heads %+v, before %+v", h, before)
		}
		m.propose(c.Next, c.Propose())
		m.voteLeaves()
		if n := internal.ForkAlarmsForTest() - alarms; n != 0 {
			t.Errorf("%d fork alarms", n)
		}
		if m.svc.SafetyHalted() {
			t.Error("halted")
		}
	})
}

// A verified commit names a block beside the committed chain, below its head. Whichever
// fetch of it comes first, and also when the header comes late, the member halts for good:
// the halt is on disk, no vote leaves, and the committed chain stays.
func TestCommitBesideTheChainHalts(t *testing.T) {
	c := internal.NewMemberChain(t, memberTop)
	beside := c.Beside(memberMissing)
	for name, f := range map[string]func(m *member){
		"the ordinary fetch first": func(m *member) {
			m.sync.FetchBlockByHash(m.lost)
			m.sync.FetchForCommittedHead(m.lost)
			m.commitLost()
		},
		"the rule's fetch first": func(m *member) {
			m.sync.FetchForCommittedHead(m.lost)
			m.sync.FetchBlockByHash(m.lost)
			m.commitLost()
		},
		"the commit first": func(m *member) { m.commitLost() },
		"the header late": func(m *member) {
			m.peer.hold(m.lost, true)
			m.commitLost()
			waitUntil(m.t, "a round without an answer", func() bool { return m.peer.requests(m.lost) > 1 })
			if m.svc.SafetyHalted() {
				m.t.Fatal("halted without the header")
			}
			m.peer.hold(m.lost, false)
			m.sync.FetchForCommittedHead(m.lost)
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := startMemberOn(t, c, internal.MissingHeaders{Committed: memberTop}, beside, false)
			before := m.heads()
			f(m)
			waitUntil(t, "the halt", m.svc.SafetyHalted)
			waitUntil(t, "the halt on disk", func() bool {
				_, err := os.Stat(hotstuff.SafetyHaltFilePath(m.dir))
				return err == nil
			})
			m.deliver(hotstuff.MsgProposal, c.Propose())
			select {
			case h := <-m.net.votes:
				t.Fatalf("a vote for %x", h)
			case <-time.After(2500 * time.Millisecond):
			}
			if h := m.heads(); h.committed != before.committed || h.committedHash != before.committedHash {
				t.Errorf("committed head %d %x", h.committed, h.committedHash)
			}
		})
	}
}

// fetchForCommittedHead is what Node.Start gives the consensus service.
func fetchForCommittedHead(s *sync.Service) func(types.Hash) { return s.FetchForCommittedHead }

func waitUntil(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); !f(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not reached: %s", what)
		}
	}
}

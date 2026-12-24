// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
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
)

// voteNet is the consensus side of the network. It keeps the blocks this member's
// first-round votes name.
type voteNet struct {
	*fetchNet
	votes chan types.Hash
}

func (n voteNet) PublishToTopic(_ context.Context, _ string, data []byte, _ ...pubsub.PubOpt) error {
	wire, err := snappy.Decode(nil, data)
	if err != nil {
		return err
	}
	if msg, err := hotstuff.DecodeConsensusMsg(wire); err == nil && msg.Type == hotstuff.MsgVote {
		n.votes <- msg.Payload.(*hotstuff.Vote).BlockHash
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
	lost types.Hash
}

func startMember(t *testing.T, c *internal.MemberChain, indexOnly, hold bool) *member {
	t.Helper()
	byHash := map[types.Hash]*block.Block{c.Next.Hash(): c.Next}
	for _, b := range c.Blocks {
		byHash[b.Hash()] = b
	}
	bc, db, hs := c.Open(t, internal.MissingHeaders{
		Gaps: []uint64{memberMissing}, NoRow: true, IndexOnly: indexOnly, Committed: memberTop,
	})
	s, peer := fetchService(t, bc, byHash)
	m := &member{t: t, c: c, bc: bc, sync: s, peer: peer, lost: c.Blocks[memberMissing-1].Hash()}
	m.net = voteNet{peer.net, make(chan types.Hash, 64)}
	peer.hold(m.lost, hold)

	hs.SetCommittedChain(hotstuff.NewDBCommittedChain(context.Background(), db))
	m.svc = hotstuff.NewService(hs, m.net, db, "/consensus", "/direct")
	m.svc.SetH2V4Identity(c.Identity)
	if err := m.svc.ConfigureVoteStore(filepath.Join(t.TempDir(), "votes"), c.Identity.GenesisHash, false); err != nil {
		t.Fatal(err)
	}
	if err := m.svc.SetOperatorVoteFloor(memberTop + 1); err != nil {
		t.Fatal(err)
	}
	m.svc.SetBlockProducer(chainCommitter{bc})
	m.svc.SetCommitQCSource(s.RequestTipCommitQCs, s.CatchUpToCommitted, fetchForCommittedHead(s))
	bc.SetUnwoundHook(m.svc.NotifyBlocksUnwound)
	if err := m.svc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.svc.Stop)
	s.SetBlockImportNotifier(m.svc)
	m.svc.SetBlockFetcher(s)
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

// commitLost names the lost block in the highest commit of all, so the votes wait until it
// has a place.
func (m *member) commitLost() {
	m.t.Helper()
	m.deliver(hotstuff.MsgDecide, &hotstuff.Decide{View: memberTop + 1, BlockHash: m.lost, CommitQC: *m.c.CommitQC(memberTop+1, m.lost)})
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

// A verified commit is the lost block. Its header comes from the peer, the wait ends and the
// member votes. The fetch stops, the applied head stays, and there is no fork alarm.
func TestMemberWithAMissingHeaderVotesAgain(t *testing.T) {
	eachDamage(t, func(t *testing.T, c *internal.MemberChain, indexOnly bool) {
		m := startMember(t, c, indexOnly, true)
		alarms := internal.ForkAlarmsForTest()
		m.commitLost()
		waitUntil(t, "the header is asked for", func() bool { return m.needs() && m.peer.requests(m.lost) > 0 })
		m.deliver(hotstuff.MsgProposal, c.Propose())
		waitUntil(t, "the proposed block is executed", func() bool { return m.bc.HasAppliedBlock(c.Next.Hash(), memberTop+1) })
		select {
		case h := <-m.net.votes:
			t.Fatalf("a vote for %x while the commit has no place", h)
		case <-time.After(500 * time.Millisecond):
		}
		m.peer.hold(m.lost, false)
		waitUntil(t, "nothing is missing any more", func() bool { return !m.needs() })
		m.voteLeaves()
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

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/sync"
)

// push sends b to the member as its leader does.
func (m *member) push(b *block.Block) {
	m.t.Helper()
	h := newFetchHost(m.t)
	if err := h.Connect(context.Background(), peer.AddrInfo{ID: m.net.h.ID(), Addrs: m.net.h.Addrs()}); err != nil {
		m.t.Fatal(err)
	}
	st, err := h.NewStream(context.Background(), m.net.h.ID(), protocol.ID(p2p.RPCBlockPushTopicV1+m.net.Encoding().ProtocolSuffix()))
	if err != nil {
		m.t.Fatal(err)
	}
	if err := sync.WriteBlockChunk(st, m.bc, b); err != nil {
		m.t.Fatal(err)
	}
	if err := st.CloseWrite(); err != nil {
		m.t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
}

func (m *member) commit(view uint64, b *block.Block) {
	m.t.Helper()
	m.deliver(hotstuff.MsgDecide, &hotstuff.Decide{View: view, BlockHash: b.Hash(), CommitQC: *m.c.CommitQC(view, b.Hash())})
}

// Whole member: a committed block that its execution refuses halts it, also when the
// blocks above it are committed before the next look at the undecided commit.
func TestMemberThatRefusesACommittedBlockHalts(t *testing.T) {
	c := internal.NewMemberChain(t, 9)
	refused, above := c.Refused()
	const view = 10
	for name, f := range map[string]func(m *member){
		"the commit of the block and that of the next one": func(m *member) {
			m.push(refused)
			m.commit(view, refused)
			m.commit(view+1, above)
		},
		"refused after both commits": func(m *member) {
			m.commit(view, refused)
			m.commit(view+1, above)
			m.push(refused)
		},
		"the commit of the next one only": func(m *member) {
			m.push(refused)
			m.push(above)
			m.commit(view+1, above)
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := startMemberOn(t, c, internal.MissingHeaders{Committed: 9}, above, true)
			f(m)
			waitUntil(t, "the halt", m.svc.SafetyHalted)
			var body []byte
			waitUntil(t, "the halt on disk", func() (ok bool) {
				var err error
				body, err = os.ReadFile(hotstuff.SafetyHaltFilePath(m.dir))
				return err == nil && len(body) > 0
			})
			if !strings.Contains(string(body), "OWN EXECUTION DIFFERS") || !strings.Contains(string(body), "refused block: "+refused.Hash().Hex()) {
				t.Fatalf("file %q", body)
			}
		})
	}
}

// Whole member: a committed block that was refused for a fault which has passed. It is
// taken without a restart, also when its body was not kept, and so are the blocks on it.
func TestMemberTakesARefusedBlockAfterTheFault(t *testing.T) {
	long := internal.NewMemberChain(t, 11)
	c, above := long.Short(9)
	for name, siblings := range map[string]int{"its body is kept": 0, "its siblings pushed out its body": 4} {
		t.Run(name, func(t *testing.T) {
			m := startMemberOn(t, c, internal.MissingHeaders{Committed: 9}, c.Next, false)
			c.StoreResult(t, m.bc, true)
			for i := range siblings {
				if _, err := m.bc.InsertChain([]block.IBlock{c.Sibling(i)}); !errors.Is(err, consensus.ErrExecutionInvalid) {
					t.Fatalf("a sibling: %v", err)
				}
			}
			m.push(c.Next)
			m.push(above[0]) // on a bad block now
			if n, body := m.bc.RefusedForTest(c.Next.Hash()); n != siblings+1 || body != (siblings == 0) {
				t.Fatalf("%d refused blocks, with the body %v", n, body)
			}
			c.StoreResult(t, m.bc, false)
			m.commit(10, c.Next)
			waitUntil(t, "the refused block is executed", func() bool { return m.bc.HasAppliedBlock(c.Next.Hash(), 10) })
			waitUntil(t, "the member may produce", func() bool { return m.e.ProductionRefused(m.e.CurrentView()+4) != "own_execution_refused_a_commit" })
			m.push(above[0])
			waitUntil(t, "the block on it is executed", func() bool { return m.bc.HasAppliedBlock(above[0].Hash(), 11) })
			if m.svc.SafetyHalted() {
				t.Fatal("halted")
			}
		})
	}
}

// Whole member without old headers, as after a start from a snapshot, that refused a block
// which nobody commits. Old commits say nothing about that block. A commit above the last
// placed one can lead to it, so the member signs nothing until its header is here.
func TestRefusedBlockAndCommitsWithoutHeaders(t *testing.T) {
	long := internal.NewMemberChain(t, 30)
	c, above := long.Short(28)
	start := func(t *testing.T) *member {
		miss := internal.MissingHeaders{Committed: 28, NoRow: true}
		for n := uint64(1); n <= 20; n++ {
			miss.Gaps = append(miss.Gaps, n)
		}
		n := uint64(len(c.Blocks))
		m := startMemberFrom(t, c, miss, c.Next, false, *c.CommitQC(n, c.Blocks[n-1].Hash()))
		for _, b := range append(slices.Clone(c.Blocks[:20]), c.Next, above[0]) {
			m.peer.hold(b.Hash(), true)
		}
		waitUntil(t, "the last commit is placed", func() bool { _, undecided := m.e.UndecidedCommit(); return !undecided })
		if _, err := m.bc.InsertChain([]block.IBlock{c.Sibling(1)}); !errors.Is(err, consensus.ErrExecutionInvalid) {
			t.Fatal(err)
		}
		return m
	}
	silent := func(m *member) bool {
		return m.e.ProductionRefused(m.e.CurrentView()+4) == "own_execution_refused_a_commit"
	}
	t.Run("old commits", func(t *testing.T) {
		m := start(t)
		for i := range 40 {
			n := uint64(i%18 + 2)
			m.commit(n, c.Blocks[n-1])
			if silent(m) {
				t.Fatalf("silent after the commit of block %d", n)
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	t.Run("a commit above the placed one", func(t *testing.T) {
		m := start(t)
		m.commit(30, above[0])
		for i := range 40 {
			if !silent(m) {
				t.Fatalf("not silent at look %d", i)
			}
			m.commit(uint64(i%18+2), c.Blocks[i%18+1])
			time.Sleep(100 * time.Millisecond)
		}
		m.push(c.Next)
		m.push(above[0])
		waitUntil(t, "the member takes part again", func() bool { return !silent(m) })
		if m.svc.SafetyHalted() {
			t.Fatal("halted")
		}
	})
}

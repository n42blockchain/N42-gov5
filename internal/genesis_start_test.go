// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// A chain restarts before its first commit, with blocks executed and voted for. Its members
// go on: genesis is their last commit. A marker that cannot be read says nothing, so such a
// member waits. A member with a floor above 0 lost its record: it does not vote either,
// before the restart or after it.
func TestRestartBeforeTheFirstCommit(t *testing.T) {
	mc := internal.NewMemberChain(t, 2)
	first := mc.Blocks[0]
	second, third := mc.ForkLater(t, 2, 2) // views 3 and 5, no commit in their headers
	for _, tc := range []struct {
		name     string
		floor    uint64
		unread   bool
		votes    bool // at the first start
		goesOn   bool // after the restart
		ownStore bool
	}{
		{name: "record intact", votes: true, goesOn: true},
		{name: "record intact, own vote store", votes: true, goesOn: true, ownStore: true},
		{name: "marker cannot be read", votes: true, unread: true},
		{name: "floor above 0", floor: 2},
		{name: "floor above 0, own vote store", floor: 2, ownStore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			starts := 0
			c := &ocChain{MemberChain: mc, voteStore: tc.ownStore, byHash: map[types.Hash]*block.Block{
				first.Hash(): first, second.Hash(): second, third.Hash(): third}}
			// The operator gives the floor once, on an empty directory.
			c.givenFloor = func() (uint64, bool) { starts++; return tc.floor, starts == 1 }
			insert := func(m *ocMember, b *block.Block) {
				t.Helper()
				if _, err := m.bc.InsertChain([]block.IBlock{b}); err != nil {
					t.Fatal(err)
				}
				m.svc.NotifyBlockImported(b.Hash(), b.TxHash())
			}
			vote := func(m *ocMember, view uint64, b *block.Block, want bool) {
				t.Helper()
				m.deliver(hotstuff.MsgTimeout, c.TimeoutOn(view-1, b)) // it enters the view
				m.deliver(hotstuff.MsgProposal, c.ProposeBlock(view, b))
				if !want {
					time.Sleep(3 * time.Second)
					m.noVote("it waits for a commit")
					return
				}
				select {
				case h := <-m.net.votes:
					if h != b.Hash() {
						t.Fatalf("a vote for %x", h)
					}
				case <-time.After(30 * time.Second):
					t.Fatal("no vote")
				}
			}

			m := c.start(t, c.Dir(t, 0), t.TempDir())
			insert(m, first)
			insert(m, second)
			vote(m, 3, second, tc.votes)
			m.stop()
			if tc.unread {
				_, db, _ := c.OpenDir(t, m.datadir)
				if err := db.Update(context.Background(), func(tx kv.RwTx) error {
					return tx.Put(modules.HeadBlockKey, []byte("HotStuffCommittedHead"), []byte{1, 2})
				}); err != nil {
					t.Fatal(err)
				}
				db.Close()
			}
			m = c.start(t, m.datadir, m.dir)
			if _, h := m.bc.AppliedHeadForTest(); h != second.Hash() {
				t.Fatalf("precondition: the executed head is %x", h)
			}
			insert(m, third)
			vote(m, 5, third, tc.goesOn)
			if m.svc.SafetyHalted() {
				t.Fatal("halted")
			}
		})
	}
}

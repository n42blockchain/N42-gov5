// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A directory without a committed-head marker: the last commit of the record gives one
// before anything is signed, and the member votes. A later commit without its header is
// measured against it and holds the votes.
func TestStartWritesAMissingMarker(t *testing.T) {
	const view = ocTop + 2
	chain := newOCChain(t)
	other := chain.s4.Hash()
	for _, voteStore := range []bool{false, true} {
		for _, held := range []bool{false, true} {
			c := chain.withVoteStore(voteStore)
			t.Run(fmt.Sprintf("a commit without a header %v, own vote store %v", held, voteStore), func(t *testing.T) {
				t.Parallel()
				m := c.start(t, c.Dir(t, ocTop, ocTop), t.TempDir(), other)
				m.decide(ocTop+1, c.at(ocTop))
				waitUntil(t, "the record", func() bool { return m.record().LastCommittedQC.BlockHash == c.at(ocTop) })
				if held {
					m.decide(ocTop+2, other)
					time.Sleep(300 * time.Millisecond)
				}
				m.stop()
				_, db, _ := c.OpenDir(t, m.datadir)
				if err := db.Update(context.Background(), func(tx kv.RwTx) error {
					return tx.Delete(modules.HeadBlockKey, []byte("HotStuffCommittedHead"))
				}); err != nil {
					t.Fatal(err)
				}
				if err := db.View(context.Background(), func(tx kv.Tx) error {
					if h := rawdb.ReadHotStuffCommittedHead(tx); h != (types.Hash{}) {
						return fmt.Errorf("the marker is still %x", h)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				db.Close()
				m = c.start(t, m.datadir, m.dir, other)
				if h := m.heads().committedHash; h != c.at(ocTop) {
					t.Fatalf("the marker is %x", h)
				}
				m.deliver(hotstuff.MsgProposal, c.ProposeBlock(view, c.Next))
				if held {
					waitUntil(t, "the header is asked for", func() bool { return m.peer.requests(other) > 1 })
					time.Sleep(2 * time.Second)
					m.noVote("without the header")
					m.peer.hold(other, false)
					waitUntil(t, "the halt", m.halted)
					return
				}
				select {
				case h := <-m.net.votes:
					if h != c.Next.Hash() {
						t.Fatalf("a vote for %x", h)
					}
				case <-time.After(30 * time.Second):
					t.Fatal("no vote")
				}
			})
		}
	}
}

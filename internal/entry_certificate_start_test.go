// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The record's entry certificate, or its lock, names a block beside the committed one. As one of the first
// round, of an earlier view, it is an ordinary end of a view: the member starts, keeps it,
// and votes. Of the commit's own view, or as a CommitQC, it halts the member.
func TestStartWithAnEntryBesideTheCommittedBlock(t *testing.T) {
	const view = ocTop + 2
	chain := newOCChain(t)
	for i := range 4 {
		voteStore, slot := i&1 != 0, []string{"entry", "lock"}[i>>1]
		for _, kind := range []string{"of an earlier view", "of the commit's view", "a CommitQC"} {
			halts, commit := kind != "of an earlier view", kind == "a CommitQC"
			c := chain.withVoteStore(voteStore)
			t.Run(fmt.Sprintf("%s/%s, own vote store %v", slot, kind, voteStore), func(t *testing.T) {
				t.Parallel()
				m := c.start(t, c.Dir(t, ocTop, ocTop), t.TempDir())
				m.decide(ocTop+1, c.at(ocTop))
				waitUntil(t, "the record", func() bool { return m.record().LastCommittedQC.BlockHash == c.at(ocTop) })
				m.stop()
				_, db, _ := c.OpenDir(t, m.datadir)
				if err := db.Update(context.Background(), func(tx kv.RwTx) error {
					rawdb.WriteHeader(tx, c.s3.Header().(*block.Header))
					rec, err := hotstuff.LoadConsensusState(tx)
					if err != nil {
						return err
					}
					qc := *c.CommitQC(ocTop, c.s3.Hash())
					if !commit {
						at := uint64(ocTop)
						if halts {
							at++
						}
						qc = c.PrepareQC(at, c.s3.Hash())
					}
					if slot == "entry" {
						rec.EntryQC = &qc
					} else {
						rec.LockedQC = qc
					}
					// The record as it is: a merge with the one on disk keeps the higher lock.
					if err := tx.Delete(modules.HotStuffState, []byte("state")); err != nil {
						return err
					}
					return hotstuff.SaveConsensusState(tx, rec)
				}); err != nil {
					t.Fatal(err)
				}
				db.Close()
				for range 2 {
					m = c.start(t, m.datadir, m.dir)
					if m.svc.SafetyHalted() != halts {
						t.Fatalf("halted %v", !halts)
					}
					if !halts && slot == "entry" {
						if qc := m.record().EntryQC; qc == nil || qc.BlockHash != c.s3.Hash() {
							t.Fatalf("the entry certificate is %v", qc)
						}
					}
					if halts {
						m.deliver(hotstuff.MsgProposal, c.ProposeBlock(view, c.Next))
						time.Sleep(2 * time.Second)
						m.noVote("halted")
					}
					m.stop()
				}
				if halts {
					return
				}
				m = c.start(t, m.datadir, m.dir)
				m.deliver(hotstuff.MsgProposal, c.ProposeBlock(view, c.Next))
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

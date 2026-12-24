// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// Two verified commits are on disk above the committed head at a start: one without its
// header, and one of a later view whose header is here. The first one is not passed over,
// wherever the record names it: no vote leaves and its header is asked for. If the later
// one's headers lead to it, the member goes on. If they lead to the committed head without
// it, these are two chains, and the member halts without that header.
func TestStartHoldsForTheLowerCommit(t *testing.T) {
	const view = ocTop + 2
	chain := newOCChain(t)
	last, before := chain.at(ocTop), chain.at(ocTop-1)
	other := chain.s3.Hash()
	put := map[string]func(rec *hotstuff.ConsensusState, qc *hotstuff.QuorumCertificate){
		"nowhere":   func(*hotstuff.ConsensusState, *hotstuff.QuorumCertificate) {},
		"undecided": func(rec *hotstuff.ConsensusState, qc *hotstuff.QuorumCertificate) { rec.UndecidedCommit = qc },
		"lock":      func(rec *hotstuff.ConsensusState, qc *hotstuff.QuorumCertificate) { rec.LockedQC = *qc },
		"last commit": func(rec *hotstuff.ConsensusState, qc *hotstuff.QuorumCertificate) {
			rec.LastCommittedQC, rec.LockedQC = *qc, *qc
		},
	}
	for _, voteStore := range []bool{false, true} {
		c := chain.withVoteStore(voteStore)
		for place, write := range put {
			for _, tc := range []struct {
				name   string
				marker int
				lower  types.Hash // without its header
			}{
				{"no place", ocTop - 2, other},
				{"on its chain", ocTop - 2, before},
				{"beside it", ocTop - 1, other},
			} {
				t.Run(fmt.Sprintf("%s/%s, own vote store %v", tc.name, place, voteStore), func(t *testing.T) {
					t.Parallel()
					m := c.start(t, c.Dir(t, tc.marker, tc.marker), t.TempDir(), tc.lower, before)
					m.decide(uint64(tc.marker), c.at(tc.marker))
					time.Sleep(300 * time.Millisecond)
					m.stop()
					_, db, _ := c.OpenDir(t, m.datadir)
					if err := db.Update(context.Background(), func(tx kv.RwTx) error {
						rawdb.WriteHeader(tx, c.Blocks[ocTop-1].Header().(*block.Header))
						rec, err := hotstuff.LoadConsensusState(tx)
						if err != nil {
							return err
						}
						rec.View = view
						later := c.CommitQC(ocTop+1, last)
						rec.EntryQC, rec.UndecidedCommit = later, later
						write(rec, c.CommitQC(ocTop, tc.lower))
						return hotstuff.SaveConsensusState(tx, rec)
					}); err != nil {
						t.Fatal(err)
					}
					db.Close()
					m = c.start(t, m.datadir, m.dir, tc.lower, before)
					if place != "nowhere" {
						for i := range 2 {
							if i > 0 {
								m = m.restart(tc.lower, before)
							}
							m.deliver(hotstuff.MsgProposal, c.ProposeBlock(view, c.Next))
							// Where the record's last commit is the lower one, it has no view of the
							// committed head: only the missing header shows the two chains then.
							if tc.name == "beside it" && place != "last commit" {
								waitUntil(t, "the halt", m.halted)
							} else {
								waitUntil(t, "the header is asked for", func() bool { return m.peer.requests(tc.lower) > 1 })
							}
							time.Sleep(3 * time.Second)
							m.noVote("without the header")
							if h := m.heads().committedHash; h != c.at(tc.marker) {
								t.Fatalf("the committed head moved to %x", h)
							}
						}
						if tc.name == "beside it" && place != "last commit" {
							return
						}
						if m.svc.SafetyHalted() {
							t.Fatal("halted without the header")
						}
					}
					if tc.name != "beside it" {
						m.peer.hold(before, false)
					}
					if tc.lower == other && place != "nowhere" {
						if place == "last commit" {
							time.Sleep(time.Second)
							m.noVote("still without the header")
							m.peer.hold(other, false)
						}
						waitUntil(t, "the halt", m.halted) // the later one's headers are here now
						m.noVote("halted")
						return
					}
					if place == "nowhere" && tc.marker < ocTop-1 {
						if _, err := m.bc.InsertChain([]block.IBlock{c.Blocks[ocTop-2]}); err != nil {
							t.Fatal(err)
						}
					}
					waitUntil(t, "the one before is executed", func() bool { return m.heads().appliedHash == before })
					// Of the last one only the header was here: a push brings its block.
					if _, err := m.bc.InsertChain([]block.IBlock{c.Blocks[ocTop-1]}); err != nil {
						t.Fatal(err)
					}
					m.svc.NotifyBlockImported(last, c.Blocks[ocTop-1].TxHash())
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
}

// The same in a member that runs, with a header missing below the later one too: it asks for
// both, and whichever comes first decides. The later commit doesn't set the first one aside.
func TestLaterCommitDoesNotSetTheLowerAside(t *testing.T) {
	const view = ocTop + 2
	chain := newOCChain(t)
	last, before := chain.at(ocTop), chain.at(ocTop-1)
	for _, voteStore := range []bool{false, true} {
		c := chain.withVoteStore(voteStore)
		for _, onChain := range []bool{true, false} {
			for _, first := range []string{"the lower one's header", "the gap"} {
				t.Run(fmt.Sprintf("on one chain %v/%s first, own vote store %v", onChain, first, voteStore), func(t *testing.T) {
					t.Parallel()
					// The gap is the block before the last one, or with the lower commit there the
					// block below that.
					lower, gap, marker := c.s3.Hash(), before, ocTop-2
					if onChain {
						lower, gap, marker = before, c.at(ocTop-2), ocTop-3
					}
					m := c.start(t, c.Dir(t, marker, marker), t.TempDir(), lower, gap, before, last)
					m.decide(uint64(marker), c.at(marker))
					m.decide(ocTop, lower)
					waitUntil(t, "the lower one is asked for", func() bool { return m.peer.requests(lower) > 0 })
					if err := m.db.Update(context.Background(), func(tx kv.RwTx) error {
						rawdb.WriteHeader(tx, c.Blocks[ocTop-1].Header().(*block.Header))
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					m.decide(ocTop+1, last)
					n := m.peer.requests(lower)
					missing := gap
					if onChain {
						missing = before // its child names it, nothing below it is known
					}
					g := m.peer.requests(missing)
					waitUntil(t, "both are asked for", func() bool { return m.peer.requests(lower) > n && m.peer.requests(missing) > g })
					prepared := &hotstuff.PrepareQCMsg{View: view, BlockHash: c.Next.Hash(), QC: c.PrepareQC(view, c.Next.Hash())}
					m.deliver(hotstuff.MsgProposal, c.ProposeBlock(view, c.Next))
					m.deliver(hotstuff.MsgPrepareQC, prepared)
					time.Sleep(2 * time.Second)
					m.noVote("with both missing")
					if h := m.heads().committedHash; h != c.at(marker) || m.svc.SafetyHalted() {
						t.Fatalf("committed head %x, halted %v", h, m.svc.SafetyHalted())
					}
					if first == "the gap" {
						m.peer.hold(gap, false)
						if !onChain {
							waitUntil(t, "the halt without the lower one's header", m.halted)
							m.noVote("halted")
							return
						}
						time.Sleep(2 * time.Second)
						m.noVote("with the gap closed")
						m.peer.hold(lower, false)
					} else {
						m.peer.hold(lower, false)
						time.Sleep(2 * time.Second)
						m.noVote("with the lower one's header")
						m.peer.hold(gap, false)
					}
					if !onChain {
						waitUntil(t, "the halt", m.halted)
						m.noVote("halted")
						return
					}
					// No peer here serves ranges: a push brings the blocks whose headers are known.
					waitUntil(t, "the gap is closed", func() bool { return m.heads().applied >= ocTop-2 })
					for _, b := range c.Blocks[ocTop-2:] {
						if _, err := m.bc.InsertChain([]block.IBlock{b}); err != nil {
							t.Fatal(err)
						}
						m.svc.NotifyBlockImported(b.Hash(), b.TxHash())
					}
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
}

// While a later commit has a gap in its headers and another one has no header, a commit of
// a lower view that stands on the committed head moves it, and no vote leaves. The gap is
// asked for although the later commit's own header is stored.
func TestLowerCommitMovesTheHeadWhileOthersHaveNoPlace(t *testing.T) {
	const from = ocTop - 4
	c := newOCChain(t)
	other, last := c.s3.Hash(), c.at(ocTop)
	m := c.start(t, c.Dir(t, from, from), t.TempDir(), other, last, c.at(ocTop-1), c.at(ocTop-2))
	if err := m.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, c.Blocks[ocTop-1].Header().(*block.Header))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	m.decide(from, c.at(from))
	m.decide(ocTop, other)
	m.decide(ocTop+1, last)
	waitUntil(t, "both are asked for", func() bool { return m.peer.requests(other) > 0 && m.peer.requests(c.at(ocTop-1)) > 0 })
	c.olderCommit(m, from+1, c.Blocks[from])
	waitUntil(t, "the lower commit is carried out", func() bool { return m.heads().committedHash == c.at(from+1) })
	m.deliver(hotstuff.MsgProposal, c.ProposeBlock(ocTop+2, c.Next))
	time.Sleep(2 * time.Second)
	m.noVote("with both missing")
	if h := m.heads().committedHash; h != c.at(from+1) || m.svc.SafetyHalted() {
		t.Fatalf("committed head %x, halted %v", h, m.svc.SafetyHalted())
	}
	m.peer.hold(c.at(ocTop-2), false)
	m.peer.hold(c.at(ocTop-1), false)
	waitUntil(t, "the halt", m.halted)
	m.noVote("halted")
	if h := m.heads().committedHash; h == last {
		t.Fatal("the later commit was carried out")
	}
}

// The lower commit's header comes first and it becomes the committed head, while a header
// between it and the later commit is missing still. No vote leaves, running and after a
// start, until that header is here: then the member goes on, or halts if the later one
// stands on another block at the lower one's height.
func TestLowerCommitIsCarriedOutBelowAGap(t *testing.T) {
	const from, view = ocTop - 3, ocTop + 2
	c := newOCChain(t)
	beside, _ := c.Fork(t, from+1)
	c.byHash[beside.Hash()] = beside
	last, gap := c.at(ocTop), c.at(ocTop-1)
	for _, onChain := range []bool{true, false} {
		for _, restarts := range []bool{false, true} {
			t.Run(fmt.Sprintf("on one chain %v/restarts %v", onChain, restarts), func(t *testing.T) {
				t.Parallel()
				lower := c.at(from + 1)
				if !onChain {
					lower = beside.Hash()
				}
				hold := []types.Hash{gap, last}
				m := c.start(t, c.Dir(t, from, from), t.TempDir(), append(hold, lower)...)
				if err := m.db.Update(context.Background(), func(tx kv.RwTx) error {
					rawdb.WriteHeader(tx, c.Blocks[ocTop-1].Header().(*block.Header))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				m.decide(from, c.at(from))
				m.decide(from+1, lower)
				m.decide(ocTop+1, last)
				waitUntil(t, "both are asked for", func() bool { return m.peer.requests(lower) > 0 && m.peer.requests(gap) > 0 })
				m.peer.hold(lower, false)
				waitUntil(t, "the lower commit is executed", func() bool { return m.heads().appliedHash == lower })
				c.inHeader(m, from+1, c.byHash[lower])
				waitUntil(t, "the lower commit is carried out", func() bool { return m.heads().committedHash == lower })
				for i := range 2 {
					if i > 0 && !restarts {
						break
					} else if i > 0 {
						m = m.restart(hold...)
					}
					n := m.peer.requests(gap)
					m.deliver(hotstuff.MsgProposal, c.ProposeBlock(view, c.Next))
					m.deliver(hotstuff.MsgPrepareQC, &hotstuff.PrepareQCMsg{View: view, BlockHash: c.Next.Hash(), QC: c.PrepareQC(view, c.Next.Hash())})
					waitUntil(t, "the gap is asked for", func() bool { return m.peer.requests(gap) > n })
					time.Sleep(2 * time.Second)
					m.noVote("with the gap open")
					if h := m.heads().committedHash; h != lower || m.svc.SafetyHalted() {
						t.Fatalf("committed head %x, halted %v", h, m.svc.SafetyHalted())
					}
				}
				m.peer.hold(gap, false)
				if !onChain {
					waitUntil(t, "the halt", m.halted)
					m.noVote("halted")
					return
				}
				for _, b := range c.Blocks[ocTop-2:] {
					if _, err := m.bc.InsertChain([]block.IBlock{b}); err != nil {
						t.Fatal(err)
					}
					m.svc.NotifyBlockImported(b.Hash(), b.TxHash())
				}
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

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p/peers"
	"github.com/n42blockchain/N42/internal/p2p/peers/scorers"
	"github.com/n42blockchain/N42/internal/sync"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// rangeServer is a node on the directory of a committed chain that serves it by ranges.
func (c *ocChain) rangeServer(t *testing.T, dir string) host.Host {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	bc, db, _ := c.OpenDir(t, dir)
	t.Cleanup(func() { cancel(); bc.Close(); db.Close() })
	h := newFetchHost(t)
	ps, err := pubsub.NewGossipSub(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	net := &fetchNet{h: h, ps: ps, st: peers.NewStatus(ctx, &peers.StatusConfig{PeerLimit: 8, ScorerParams: &scorers.Config{}})}
	if _, err := sync.NewService(ctx, sync.WithP2P(net), sync.WithChainService(bc)); err != nil {
		t.Fatal(err)
	}
	return h
}

func (m *ocMember) connect(h host.Host) {
	m.t.Helper()
	own := m.peer.net
	if err := own.h.Connect(context.Background(), peer.AddrInfo{ID: h.ID(), Addrs: h.Addrs()}); err != nil {
		m.t.Fatal(err)
	}
	own.st.Add(nil, h.ID(), h.Addrs()[0], network.DirOutbound)
	own.st.SetConnectionState(h.ID(), peers.PeerConnected)
}

// A member knows a commit above its committed head, whose header is here and names its
// parent. It pulls a certified range from a peer. When that is the commit's chain all of it
// is executed. When it is another one, the block below the place where the two part is
// executed, none at it or above, and the member halts. The block that was executed may be of
// the other chain, so the halt file names it. After each start, with the file and without
// it, no vote leaves, nothing is committed, and a further pull ends at the same place.
func TestPulledRangeBesideAKnownCommit(t *testing.T) {
	const from, view = ocTop - 5, ocTop + 20
	c := newOCChain(t)
	_, child := c.Fork(t, from+2)
	served := c.Dir(t, ocTop, ocTop)
	t.Cleanup(syncanchor.SetForTest(syncanchor.Enforce)) // as a node of profile 1 has it
	for _, pipelined := range []bool{false, true} {
		for _, voteStore := range []bool{false, true} {
			for _, same := range []bool{true, false} {
				t.Run(fmt.Sprintf("pipelined %v/own vote store %v/one chain %v", pipelined, voteStore, same), func(t *testing.T) {
					oc := *c.withVoteStore(voteStore)
					oc.byHash = nil // the other peer has no block: all of them come by ranges
					m := oc.start(t, c.Dir(t, from, from), t.TempDir())
					server := oc.rangeServer(t, served)
					known, knownView := child, uint64(view)
					if same { // the headers above it name commits of the views of their heights
						known, knownView = c.Blocks[from+2], from+3
					}
					if err := m.db.Update(context.Background(), func(tx kv.RwTx) error {
						rawdb.WriteHeader(tx, known.Header().(*block.Header))
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					m.decide(from, c.at(from))
					m.decide(knownView, known.Hash())
					pull := func() {
						m.bc.SetCatchUpPipeline(pipelined)
						m.sync.NoteCommitAnchor(c.at(ocTop), ocTop)
						m.sync.CatchUpToCommitted(c.at(ocTop), ocTop)
					}
					m.connect(server)
					pull()
					if same {
						waitUntil(t, "the range is executed", func() bool { return m.heads().appliedHash == c.at(ocTop) })
						if m.svc.SafetyHalted() {
							t.Fatal("halted")
						}
						return
					}
					ended := func(when string) {
						t.Helper()
						m.deliver(hotstuff.MsgProposal, c.ProposeBlock(view+1, c.Blocks[from+1]))
						time.Sleep(2 * time.Second)
						m.noVote(when)
						if h := m.heads(); h.appliedHash != c.at(from+1) || h.committedHash != c.at(from) {
							t.Fatalf("%s: applied %d %x, committed %d", when, h.applied, h.appliedHash, h.committed)
						}
					}
					waitUntil(t, "the halt", m.halted)
					text, _ := os.ReadFile(hotstuff.SafetyHaltFilePath(m.dir))
					for _, part := range []string{known.Hash().Hex(), fmt.Sprintf("number %d to %d", from+1, from+1)} {
						if !strings.Contains(string(text), part) {
							t.Fatalf("the halt file does not name %q: %s", part, text)
						}
					}
					ended("halted")
					for _, file := range []bool{true, false, false} {
						m.stop()
						if !file {
							if err := os.Remove(hotstuff.SafetyHaltFilePath(m.dir)); err != nil {
								t.Fatal(err)
							}
						}
						if m = m.restart(); !m.svc.SafetyHalted() {
							t.Fatalf("with the file %v: not halted", file)
						}
						ended("started again")
						m.connect(server)
						pull()
						waitUntil(t, "the halt again", m.halted)
						ended("pulled again")
					}
				})
			}
		}
	}
}

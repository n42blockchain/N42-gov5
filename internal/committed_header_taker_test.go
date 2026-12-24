// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
)

// Send is the request of a range: this peer serves blocks by hash only.
func (f *fetchNet) Send(context.Context, interface{}, string, peer.ID) (network.Stream, error) {
	return nil, errors.New("no ranges here")
}

// A follower without keys learns a verified commit of a block it does not have. Beside the
// committed chain, however deep, the commit is refused and reported as a conflict, and the
// committed chain stays. On the chain it is committed.
func TestFollowerReportsACommitBesideItsChain(t *testing.T) {
	const top = 321
	c := internal.NewMemberChain(t, top)
	conflicts := prometheus.GetOrCreateCounter("chain_commit_conflict_total", false)
	for _, tc := range []struct {
		name      string
		named     *block.Block
		committed int
		beside    bool
	}{
		{"well below the committed head", c.Beside(20), top, true},
		{"just below it", c.Beside(top - 5), top, true},
		{"at it", c.Beside(top), top, true},
		{"beside the applied head, which no commit names", c.Beside(top), top - 1, false},
		{"the next block", c.Next, top, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.named.Hash()
			bc, _, hs := c.Open(t, internal.MissingHeaders{Committed: tc.committed})
			s, p := fetchService(t, bc, map[types.Hash]*block.Block{h: tc.named})
			f, err := hotstuff.NewDecideFollower(hs, bc, p.net, c.Identity)
			if err != nil {
				t.Fatal(err)
			}
			f.SetCatchUp(s.CatchUpToHash)
			f.SetTipPoll(func(context.Context) []hotstuff.TipCommitQC {
				return []hotstuff.TipCommitQC{{Peer: "p", QC: c.CommitQC(top+2, h)}}
			}, s.CatchUpToCommitted)
			s.SetBlockNamer(f)
			f.SetBodyHere(s.BlockBodyHere)
			before := conflicts.Get()
			_, was, _, _ := bc.HotStuffCommittedHead()
			f.PollTipNow(context.Background())
			if err := f.Start(); err != nil {
				t.Fatal(err)
			}
			defer f.Stop()
			committed := func() types.Hash { _, h, _, _ := bc.HotStuffCommittedHead(); return h }
			if !tc.beside {
				waitUntil(t, "the commit", func() bool { return committed() == h })
				if conflicts.Get() != before {
					t.Error("a conflict on one chain")
				}
				return
			}
			waitUntil(t, "the conflict", func() bool { return conflicts.Get() > before })
			waitUntil(t, "the commit is given up", func() bool { return f.PendingCount() == 0 })
			if committed() != was {
				t.Errorf("the committed head moved to %x", committed())
			}
		})
	}
}

// The header is asked for before the sync service knows the consensus service. Nobody
// takes it then, so the fetch does not count as done: once the two are connected the rule
// gets the header, and the member votes again, or halts where the commit is beside the chain.
func TestMemberAsksBeforeItsHeadersAreTaken(t *testing.T) {
	if internal.RaceEnabledForTest() {
		t.Skip("an import that runs while SetBlockImportNotifier writes its plain field is a data race of its own")
	}
	early := func(m *member) {
		before := m.heads()
		m.sync.FetchForCommittedHead(m.lost)
		waitUntil(m.t, "the block is asked for", func() bool { return m.peer.requests(m.lost) > 0 })
		time.Sleep(500 * time.Millisecond)
		if h := m.heads(); h != before {
			m.t.Errorf("heads %+v, before %+v", h, before)
		}
	}
	c := internal.NewMemberChain(t, memberTop).Later()
	for name, indexOnly := range map[string]bool{"header record gone": false, "hash -> number gone": true} {
		t.Run(name, func(t *testing.T) {
			m := startMemberOn(t, c, internal.MissingHeaders{Gaps: []uint64{memberMissing}, NoRow: true, IndexOnly: indexOnly, Committed: memberTop},
				c.Blocks[memberMissing-1], false, early)
			m.commitLostIn(memberMissing)
			waitUntil(t, "nothing is missing any more", func() bool { return !m.needs() })
			m.propose(c.Next, c.Propose())
			m.voteLeaves()
			if m.svc.SafetyHalted() {
				t.Error("halted")
			}
		})
	}
	t.Run("beside the chain", func(t *testing.T) {
		m := startMemberOn(t, c, internal.MissingHeaders{Committed: memberTop}, c.Beside(memberMissing), false, early)
		m.commitLost()
		waitUntil(t, "the halt", m.svc.SafetyHalted)
	})
}

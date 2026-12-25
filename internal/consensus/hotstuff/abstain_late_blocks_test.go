// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// lateNet is the network of a member that gets view reports.
type lateNet struct {
	*ffNet
	*v14Net
}

// lateMember comes back with chain[1:5] on disk, no vote record and a floor: given, or
// from the reports of the others. The others go on up to block top.
func lateMember(t *testing.T, given bool, top int) *ffMember {
	m := newFFMember(t, false, 26)
	m.t, m.started = t, true
	for i := uint64(9); i <= uint64(top); i++ {
		last := m.commits[i-1]
		h := ffHeader(t, i, last.BlockHash, ViewNumber(22+i), &last)
		m.chain, m.commits = append(m.chain, h), append(m.commits, p1CommitQC(t, m.setup, csStartIdentity, ViewNumber(22+i), h.Hash()))
	}
	if given {
		m.flags = func(s *Service) error { return s.SetOperatorVoteFloor(24) }
	} else {
		reports := newV14Net("self")
		for i := 1; i < len(m.setup.keys); i++ { // the member is 0
			e := v14Responder(t, m.setup, i, 22, p1VoteQC(t, m.setup, csStartIdentity, 21, m.chain[4].Hash()))
			e.EnableH2V4(csStartIdentity)
			signedUpTo(e, 21) // it is among the signers of the lock
			reports.addEngine(fmt.Sprint(i), e)
		}
		m.flags = func(s *Service) error {
			s.p2p = lateNet{m.net, reports}
			s.AllowFloorFromReports()
			return nil
		}
	}
	m.start()
	t.Cleanup(func() { m.stop(false) })
	m.wait("a floor", func() bool {
		m.e.mu.Lock()
		defer m.e.mu.Unlock()
		return m.e.hasFloorLocked()
	})
	return m
}

func (m *ffMember) abstains() bool { _, pending := m.e.VoteFloor(); return pending }

// committed gives the CommitQC of block i.
func (m *ffMember) committed(i int) {
	_ = p1Deliver(m.e, MsgDecide, &Decide{View: m.commits[i].View, BlockHash: m.chain[i].Hash(), CommitQC: m.commits[i]})
}

// TestAbstentionEndsWhileCommitsGoOn: a member comes back while the others commit a
// block in every tick, and each block is imported here some ticks after its commit, so
// that later commits are here already. The abstention ends all the same, also with more
// commits ahead than are kept.
func TestAbstentionEndsWhileCommitsGoOn(t *testing.T) {
	const tick = 10 * time.Millisecond
	for _, given := range []bool{false, true} {
		for _, late := range []float64{0.5, 1.5, 5, 30, maxAbstentionCommits + 44} {
			t.Run(fmt.Sprintf("given floor=%v/%v ticks late", given, late), func(t *testing.T) {
				m := lateMember(t, given, int(late)+44)
				begin, imported := time.Now(), 5
				for i := 5; i < len(m.chain); {
					// It may end just before the commit that this turn gives.
					before := m.commits[i-1].View
					now := float64(time.Since(begin)) / float64(tick)
					switch {
					case float64(imported-5)+late <= now && imported < i:
						m.store(m.chain[imported])
						m.s.NotifyBlockImported(m.chain[imported].Hash(), types.Hash{})
						imported++
					case float64(i-5) <= now:
						m.committed(i)
						i++
					default:
						time.Sleep(tick / 20)
					}
					if !m.abstains() {
						if floor, _ := m.e.VoteFloor(); floor <= before {
							t.Fatalf("floor %d, not above the last commit's view %d", floor, before)
						}
						if st := storedState(t, m.db); st.VoteFloorPending || st.LockedQC.View <= 24 {
							t.Fatalf("record: pending %v, lock of view %d", st.VoteFloorPending, st.LockedQC.View)
						}
						t.Logf("ended after %d commits, %d blocks imported", i-5, imported-5)
						return
					}
				}
				t.Fatalf("still abstaining after %d commits, %d blocks imported", len(m.chain)-5, imported-5)
			})
		}
	}
}

// A run of blocks is imported with a notice for its last one only, which is above every
// commit kept, and the last commit is above that. Another commit comes with each look.
func TestAbstentionEndsAfterAJump(t *testing.T) {
	const tail, top = maxAbstentionCommits + 20, maxAbstentionCommits + 200
	m := lateMember(t, true, top)
	i := 5
	for ; i <= tail+5; i++ {
		m.committed(i)
	}
	m.wait("the service has tried every commit", func() bool {
		m.s.pendingMu.Lock()
		defer m.s.pendingMu.Unlock()
		p := m.s.pendingCommits[m.chain[tail+5].Hash()]
		return p != nil && p.failures > 0
	})
	for _, h := range m.chain[5 : tail+1] {
		m.store(h)
	}
	if !m.abstains() {
		t.Fatal("ended without a notice")
	}
	m.s.NotifyBlockImported(m.chain[tail].Hash(), types.Hash{})
	for ; m.abstains(); i++ {
		if i > top {
			t.Fatal("still abstaining after the jump")
		}
		m.committed(i)
		time.Sleep(2 * time.Millisecond)
	}
}

// Up to the marker only a block on the canonical chain counts, also when another one was
// imported here. Above it the block must have been imported.
func TestKeptCommitBesideTheChainDoesNotCount(t *testing.T) {
	m := lateMember(t, true, 8)
	m.store(m.k)
	m.store(m.chain[5])
	m.e.mu.Lock()
	defer m.e.mu.Unlock()
	for h, imported := range map[types.Hash]bool{m.k.Hash(): true, m.chain[5].Hash(): false} {
		if imported {
			m.e.rememberImported(h, types.Hash{})
		}
		m.e.abstentionCommits = []QuorumCertificate{{View: 27, BlockHash: h}}
		m.e.placeAbstentionCommitLocked()
		if v := m.e.persistedCommitted.View; v >= 27 {
			t.Fatalf("block %x counts, imported %v", h, imported)
		}
	}
	m.e.abstentionCommits = []QuorumCertificate{{View: 27, BlockHash: m.chain[3].Hash()}}
	m.e.placeAbstentionCommitLocked()
	if v := m.e.persistedCommitted.View; v != 27 {
		t.Fatalf("a block of the canonical chain does not count (view %d)", v)
	}
}

// The commits kept are bounded: the lowest above the floor stay.
func TestCommitsKeptWhileAbstainingAreBounded(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	e.StartNoJournalAbstain()
	e.mu.Lock()
	defer e.mu.Unlock()
	note := func(view ViewNumber) {
		e.noteAbstentionCommitLocked(&QuorumCertificate{View: view, BlockHash: types.Hash{byte(view), byte(view >> 8), 1}})
	}
	want := func(first, last ViewNumber, n int) {
		t.Helper()
		if k := e.abstentionCommits; len(k) != n || k[0].View != first || k[n-1].View != last {
			t.Fatalf("%d commits of views %d to %d, want %d of %d to %d", len(k), k[0].View, k[len(k)-1].View, n, first, last)
		}
	}
	for v := ViewNumber(11); v <= maxAbstentionCommits+50; v++ {
		note(v)
		note(v)
	}
	want(11, maxAbstentionCommits+10, maxAbstentionCommits)
	note(1000)
	want(11, maxAbstentionCommits+10, maxAbstentionCommits)
	note(5)
	want(5, maxAbstentionCommits+9, maxAbstentionCommits)
	e.collectedFloor = 100
	note(100)
	note(1000)
	want(101, 1000, maxAbstentionCommits+9-100+1)
}

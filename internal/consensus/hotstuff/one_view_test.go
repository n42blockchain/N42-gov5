// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// Two certificates of one view for two blocks, one of them a commit, halt a member that
// votes when the second one is seen, by whatever message and in whatever order, with no
// header of either block. The evidence has both in full, although the second one is held
// nowhere else. The same certificate twice changes nothing.
func TestTwoCertificatesOfOneViewHalt(t *testing.T) {
	defer func(d time.Duration) { commitAskInterval = d }(commitAskInterval)
	commitAskInterval = 100 * time.Millisecond
	const view = ViewNumber(30)
	c, l := types.Hash{0xC1}, types.Hash{0x11}
	timeoutOf := func(m *ffMember, v ViewNumber, qc QuorumCertificate) *TimeoutMessage {
		return &TimeoutMessage{View: v, HighQC: qc, Sender: 2, Signature: m.setup.keys[2].Sign(H2V4TimeoutSigningMessage(csStartIdentity, v)).Marshal()}
	}
	roads := map[string]func(m *ffMember, qc QuorumCertificate){
		"timeout":      func(m *ffMember, qc QuorumCertificate) { m.deliver(MsgTimeout, timeoutOf(m, m.e.CurrentView(), qc)) },
		"late timeout": func(m *ffMember, qc QuorumCertificate) { m.deliver(MsgTimeout, timeoutOf(m, view, qc)) },
		"late prepareqc": func(m *ffMember, qc QuorumCertificate) {
			_ = p1Deliver(m.e, MsgPrepareQC, &PrepareQCMsg{View: qc.View, BlockHash: qc.BlockHash, QC: qc})
		},
		"proposal": func(m *ffMember, qc QuorumCertificate) {
			v := m.e.CurrentView()
			_ = p1Deliver(m.e, MsgProposal, p1Proposal(m.setup, csStartIdentity, v, types.Hash{0x99}, qc, int(m.e.LeaderForView(v, m.e.CurrentValidatorSet()))))
		},
		"late proposal": func(m *ffMember, qc QuorumCertificate) {
			_ = p1Deliver(m.e, MsgProposal, p1Proposal(m.setup, csStartIdentity, view, types.Hash{0x99}, qc, int(m.e.LeaderForView(view, m.e.CurrentValidatorSet()))))
		},
	}
	started := func(t *testing.T, lock *QuorumCertificate) *ffMember {
		m := newFFMember(t, true, 26)
		if lock == nil {
			lock = &m.commits[4]
		}
		m.record(29, *lock)
		m.start()
		return m
	}
	check := func(t *testing.T, m *ffMember, sent int, halts bool) {
		t.Helper()
		if written := m.haltFile() != ""; written != halts || m.s.SafetyHalted() != halts {
			t.Fatalf("halt written %v, want %v", written, halts)
		}
		if time.Sleep(150 * time.Millisecond); halts && m.net.count() != sent {
			t.Fatalf("sent %v", m.net.sent[sent:])
		}
		if halts {
			m.wait("evidence with both certificates in full", func() bool {
				certs, _, err := decodeForkEvidence(m.evidence())
				return err == nil && wholeEvidence(certs) && certs[0].View == view && certs[1].View == view
			})
		}
	}
	for road, bring := range roads {
		for _, lockHigher := range []bool{false, true} {
			for _, other := range []bool{true, false} {
				t.Run(fmt.Sprintf("commit first/%s/lock higher=%v/other block=%v", road, lockHigher, other), func(t *testing.T) {
					m := started(t, nil)
					defer m.stop(true)
					m.decide(view, c, p1CommitQC(t, m.setup, csStartIdentity, view, c))
					if lockHigher {
						m.adopt(view+4, types.Hash{0x12})
					}
					for m.leads(m.e.CurrentView()) {
						m.adopt(m.e.CurrentView(), types.Hash{0x13})
						m.e.mu.Lock()
						_ = m.e.advanceToView(m.e.roundState.CurrentView() + 1)
						m.e.mu.Unlock()
					}
					if m.haltFile() != "" {
						t.Fatal("halted before")
					}
					h, sent := c, m.net.count()
					if other {
						h = l
					}
					bring(m, p1VoteQC(t, m.setup, csStartIdentity, view, h))
					check(t, m, sent, other)
				})
			}
		}
	}
	for _, restored := range []bool{true, false} {
		for _, other := range []bool{true, false} {
			t.Run(fmt.Sprintf("lock first/restored=%v/other block=%v", restored, other), func(t *testing.T) {
				m := started(t, nil)
				h := l
				if !other {
					h = c
				}
				qc := p1VoteQC(t, m.setup, csStartIdentity, view, h)
				if restored {
					m.stop(true)
					m.record(view+1, qc)
					m.start()
				} else {
					m.adopt(view, h)
				}
				defer m.stop(true)
				sent := m.net.count()
				m.decide(view, c, p1CommitQC(t, m.setup, csStartIdentity, view, c))
				check(t, m, sent, other)
			})
		}
	}
	t.Run("two commits", func(t *testing.T) {
		m := started(t, nil)
		defer m.stop(true)
		sent := 0
		for i, h := range []types.Hash{c, {0x20}, l} { // the second one is of a later view: c waits on the list
			qc := p1CommitQC(t, m.setup, csStartIdentity, view+ViewNumber(i%2), h)
			sent = m.net.count()
			if err := m.e.TakeCommitQC(&qc, "test"); err != nil {
				t.Fatal(err)
			}
			if i < 2 && m.haltFile() != "" {
				t.Fatal("halted before")
			}
		}
		check(t, m, sent, true)
	})
}

// A member that votes compares a verified commit with a later lock of the first round, in the
// round after the header came that shows them on two chains. Then nothing on the lock's
// chain gets a vote and no halt is written; the CommitQC of the lock's block halts. On one
// chain nothing is held for it.
func TestCommitBesideALaterLockInAMemberThatVotes(t *testing.T) {
	defer func(d time.Duration) { commitAskInterval = d }(commitAskInterval)
	commitAskInterval = 50 * time.Millisecond
	for _, beside := range []bool{true, false} {
		for _, last := range []string{"commit", "lock", "between"} {
			t.Run(fmt.Sprintf("beside=%v/last header=%s", beside, last), func(t *testing.T) {
				m := newFFMember(t, true, 26)
				m.record(26, m.commits[4])
				c := m.chain[5]
				if beside {
					c = ffHeader(t, 5, m.chain[4].Hash(), 30, nil)
				}
				between := ffHeader(t, 6, m.chain[5].Hash(), 31, nil)
				lock := ffHeader(t, 7, between.Hash(), 32, nil)
				headers := map[string]*block.Header{"commit": c, "between": between, "lock": lock}
				if beside || last != "commit" {
					m.store(m.chain[5])
				}
				for what, h := range headers {
					if what != last {
						m.store(h)
					}
				}
				m.start()
				defer m.stop(false)
				holds := func() int {
					m.e.mu.Lock()
					defer m.e.mu.Unlock()
					return len(m.e.ch.later.holds)
				}
				m.decide(30, c.Hash(), p1CommitQC(t, m.setup, csStartIdentity, 30, c.Hash()))
				m.adopt(34, lock.Hash())
				time.Sleep(4 * commitAskInterval)
				// The lock's headers down to the committed head are enough, without the commit's own.
				if shown := beside && last == "commit"; (holds() != 0) != shown || m.s.SafetyHalted() {
					t.Fatalf("before the last header: %d holds, halted %v", holds(), m.s.SafetyHalted())
				}
				m.store(headers[last])
				if !beside {
					if time.Sleep(4 * commitAskInterval); holds() != 0 || m.s.SafetyHalted() || m.haltFile() != "" {
						t.Fatal("held or halted on one chain")
					}
					return
				}
				m.wait("the hold", func() bool { return holds() == 1 })
				m.e.mu.Lock()
				v, _, _ := m.e.checkCommittedHead(lock.Hash())
				m.e.mu.Unlock()
				if v == headAllow || m.s.SafetyHalted() || m.haltFile() != "" {
					t.Fatalf("verdict %v for the lock's block, halted %v", v, m.s.SafetyHalted())
				}
				qc := p1CommitQC(t, m.setup, csStartIdentity, 34, lock.Hash())
				_ = m.e.TakeCommitQC(&qc, "test")
				m.wait("the halt", func() bool { return m.s.SafetyHalted() && m.haltFile() != "" })
			})
		}
	}
}

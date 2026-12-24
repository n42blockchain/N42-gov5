// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// laterStep is a header (view 0) or a certificate that comes.
type laterStep struct {
	h      types.Hash
	num    uint64
	parent types.Hash
	view   ViewNumber
	first  bool // of the first round: it becomes the lock
}

func (r *waitingRig) step(s laterStep) {
	switch {
	case s.view == 0:
		r.header(s.h, s.num, s.parent)
	case s.first:
		qc := p1VoteQC(r.t, r.a.setup, p1TestIdentity, s.view, s.h)
		r.a.e.mu.Lock()
		r.a.e.roundState.UpdateLockedQC(&qc)
		r.a.e.mu.Unlock()
	default:
		r.commit(s.h, s.view)
	}
}

func (r *waitingRig) laterHolds() int {
	r.a.e.mu.Lock()
	defer r.a.e.mu.Unlock()
	return len(r.a.e.ch.later.holds)
}

// A verified commit k of view 10 and a certificate of view 12 for another block b. Each proof
// alone, for a CommitQC and for a certificate of the first round, whatever comes last. The
// marker is m at height 1.
func TestLaterCertificateNotAboveACommit(t *testing.T) {
	a := func(h int) types.Hash { return wcBlock(0xA0, h) }
	hdr := func(h types.Hash, num uint64, parent types.Hash) laterStep {
		return laterStep{h: h, num: num, parent: parent}
	}
	m, none := a(1), types.Hash{0xCC}
	for _, tc := range []struct {
		name  string
		k, b  types.Hash
		steps []laterStep // the headers and what else is known
		apart bool
	}{
		{"a: k's headers lead down to b, whose header is missing", a(5), a(3),
			[]laterStep{hdr(a(5), 5, a(4)), hdr(a(4), 4, a(3))}, true},
		{"b: another block at k's height", wcBlock(0xB0, 3), a(5),
			[]laterStep{hdr(wcBlock(0xB0, 3), 3, wcBlock(0xB0, 2)), hdr(a(5), 5, a(4)), hdr(a(4), 4, a(3)), hdr(a(3), 3, a(2))}, true},
		{"c: down to a block committed before k", none, a(4),
			[]laterStep{{h: m, view: 5}, hdr(a(4), 4, a(3)), hdr(a(3), 3, a(2)), hdr(a(2), 2, m)}, true},
		{"c: b itself was committed before k", none, m, []laterStep{{h: m, view: 5}}, true},
		{"c: the same, k is its child", a(2), m, []laterStep{{h: m, view: 5}, hdr(a(2), 2, m)}, true},
		{"d: b is lower, nothing between is here", a(5), wcBlock(0xB0, 3),
			[]laterStep{hdr(a(5), 5, a(4)), hdr(wcBlock(0xB0, 3), 3, wcBlock(0xB0, 2))}, true},
		{"d: b is at the same height", a(5), wcBlock(0xB0, 5),
			[]laterStep{hdr(a(5), 5, a(4)), hdr(wcBlock(0xB0, 5), 5, wcBlock(0xB0, 4))}, true},
		{"b: b is one higher and names another parent, whose header is missing", a(5), wcBlock(0xB0, 6),
			[]laterStep{hdr(a(5), 5, a(4)), hdr(wcBlock(0xB0, 6), 6, wcBlock(0xB0, 5))}, true},
		{"above: b is one higher and names k", a(2), a(3), []laterStep{{h: m, view: 5}, hdr(a(3), 3, a(2))}, false},
		{"nothing: b is two higher and the header between is missing", a(5), wcBlock(0xB0, 7),
			[]laterStep{hdr(a(5), 5, a(4)), hdr(wcBlock(0xB0, 7), 7, wcBlock(0xB0, 6))}, false},
		{"d: and the headers show another block at b's height", a(5), wcBlock(0xB0, 3),
			[]laterStep{hdr(a(5), 5, a(4)), hdr(a(4), 4, a(3)), hdr(a(3), 3, a(2)), hdr(wcBlock(0xB0, 3), 3, wcBlock(0xB0, 2))}, true},
		{"nothing: a header is missing", none, a(4), []laterStep{{h: m, view: 5}, hdr(a(4), 4, a(3)), hdr(a(2), 2, m)}, false},
		{"nothing: no header at all", none, a(4), []laterStep{{h: m, view: 5}}, false},
		{"above k by its hash", a(3), a(5), []laterStep{{h: m, view: 5}, hdr(a(5), 5, a(4)), hdr(a(4), 4, a(3))}, false},
	} {
		for _, first := range []bool{true, false} {
			all := append([]laterStep{{h: tc.k, view: 10}, {h: tc.b, view: 12, first: first}}, tc.steps...)
			for last := range all { // each of them comes last once
				t.Run(fmt.Sprintf("%s/first round=%v/last=%d", tc.name, first, last), func(t *testing.T) {
					r := newWaitingRig(t)
					var halts []string
					r.a.e.setForkHalt(func(evidence string) { halts = append(halts, evidence) })
					for i, s := range all {
						if i != last {
							r.step(s)
							chVerdict(r.a.e, a(6))
						}
					}
					r.step(all[last])
					r.needs() // the round
					wantHalts, wantHolds := 0, 0
					if tc.apart && first {
						wantHolds = 1
					} else if tc.apart {
						wantHalts = 1
					}
					if n := r.laterHolds(); len(halts) != wantHalts || n != wantHolds {
						t.Fatalf("%d halts %v, %d holds", len(halts), halts, n)
					}
					if tc.apart && chVerdict(r.a.e, wcBlock(0xD0, 6)) == headAllow {
						t.Fatal("a block beside the commit gets a vote")
					}
					for _, s := range halts {
						// Two commits at one height are shown by the ordinary comparison as well.
						if strings.HasPrefix(tc.name, "d: b is") && !strings.Contains(s, "by their own headers") && !strings.Contains(s, "higher of the two: "+tc.b.Hex()+" number 5") {
							t.Fatalf("the heights are not named: %q", s)
						}
						if !strings.Contains(s, tc.k.Hex()) || !strings.Contains(s, tc.b.Hex()) {
							t.Fatalf("evidence %q", s)
						}
					}
					if wantHolds == 0 {
						return
					}
					// The evidence becomes a CommitQC.
					r.step(laterStep{h: tc.b, view: 12})
					r.needs()
					if len(halts) != 1 {
						t.Fatalf("its CommitQC came: %d halts", len(halts))
					}
				})
			}
		}
	}
}

// The way down from the later certificate's block has passed the height of k when the header
// of k comes, and stops at a missing one below. The block at that height is compared all the
// same.
func TestHeaderOfTheCommitComesLast(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("first round=%v", first), func(t *testing.T) {
			r, halts := newWaitingRig(t), 0
			r.a.e.setForkHalt(func(string) { halts++ })
			k, b := wcBlock(0xB0, 10), wcBlock(0xA0, 15)
			r.commit(k, 10)
			r.header(wcBlock(0xA0, 8), 8, wcBlock(0xA0, 7))
			r.grow(0xA0, wcBlock(0xA0, 8), 9, 15)
			r.step(laterStep{h: b, view: 12, first: first})
			r.needs()
			if n := r.laterHolds(); halts != 0 || n != 0 {
				t.Fatalf("without the header: %d halts, %d holds", halts, n)
			}
			r.header(k, 10, wcBlock(0xB0, 9))
			r.needs()
			if n := r.laterHolds(); first && (halts != 0 || n != 1) || !first && halts != 1 {
				t.Fatalf("%d halts, %d holds", halts, n)
			}
		})
	}
}

// The marker's block has certificates of views 5 and 12, and k one of view 10. In whatever
// order they come the member halts, and the halt names the views of both. Without k, or with
// k of a view above both, there is nothing.
func TestMarkerCommittedAgainAboveAnotherCommit(t *testing.T) {
	m, k := wcBlock(0xA0, 1), wcBlock(0xA0, 2)
	for _, withHeader := range []bool{false, true} { // k is the child of m
		for _, views := range [][]ViewNumber{{5, 10, 12}, {5, 12, 10}, {10, 5, 12}, {10, 12, 5}, {12, 5, 10}, {12, 10, 5}} {
			r := newWaitingRig(t)
			var halts []string
			r.a.e.setForkHalt(func(evidence string) { halts = append(halts, evidence) })
			if withHeader {
				r.header(k, 2, m)
			}
			for _, v := range views {
				h := m
				if v == 10 {
					h = k
				}
				r.commit(h, v)
			}
			r.needs()
			if len(halts) != 1 || !strings.Contains(halts[0], "view 10\n") || !strings.Contains(halts[0], "view 12,") {
				t.Fatalf("%v, k's header %v: halts %v", views, withHeader, halts)
			}
		}
	}
	for _, kView := range []ViewNumber{0, 13} {
		r, halts := newWaitingRig(t), 0
		r.a.e.setForkHalt(func(string) { halts++ })
		r.header(k, 2, m)
		r.commit(m, 5)
		if kView != 0 {
			r.commit(k, kView)
		}
		r.commit(m, 12)
		r.needs()
		if r.want("ordinary", k, headAllow, 0, types.Hash{}); halts != 0 || r.laterHolds() != 0 {
			t.Fatalf("k of view %d: %d halts, %d holds", kView, halts, r.laterHolds())
		}
	}
}

// The marker, a commit above it and a later one that covers both are one chain. The view of
// the covering one is not the marker's: no halt, and no hold once the headers are here.
func TestCoveringCertificateIsNotTheMarkersOwn(t *testing.T) {
	m, k, x, next := wcBlock(0xA0, 1), wcBlock(0xA0, 3), wcBlock(0xA0, 5), wcBlock(0xA0, 6)
	for _, own := range []bool{true, false} {
		r, halts := newWaitingRig(t), 0
		r.a.e.setForkHalt(func(string) { halts++ })
		if own {
			r.commit(m, 5)
		}
		r.commit(k, 6)
		r.commit(x, 20)
		for _, h := range []int{6, 5, 4, 2, 3} {
			r.header(wcBlock(0xA0, h), uint64(h), wcBlock(0xA0, h-1))
			chVerdict(r.a.e, next)
			r.needs()
			r.a.e.compareLateCommits()
		}
		if r.want("all here", next, headAllow, 0, types.Hash{}); halts != 0 || r.laterHolds() != 0 {
			t.Fatalf("own %v: %d halts, %d holds", own, halts, r.laterHolds())
		}
	}
}

// propose gives the member a proposal for child with a justify of view-1 for the block at,
// or an older justify, and reports whether it votes.
func (m *ffMember) propose(child *block.Header, justify func(view ViewNumber) QuorumCertificate) bool {
	m.t.Helper()
	view := m.e.CurrentView() + 2
	for m.leads(view) {
		view++
	}
	qc := justify(view - 1)
	m.net.mu.Lock()
	m.net.sent = nil
	m.net.mu.Unlock()
	h, parent := child.Hash(), child.ParentHash
	_ = p1Deliver(m.e, MsgProposal, p1Proposal(m.setup, csStartIdentity, view, h, qc, int(m.e.LeaderForView(view, m.e.CurrentValidatorSet()))))
	p1Event(m.t, m.e, EventBlockHeaderKnown, h, parent)
	p1Event(m.t, m.e, EventBlockChecked, h, parent)
	m.store(child)
	_ = m.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent, Executed: true})
	for range 30 {
		if m.net.has(MsgVote) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// The head is a verified commit, and a certificate of the first round of a later view for the
// block below it is here. Blocks beside the head get no vote, blocks above it get one by the
// lock rule. The CommitQC of that later view halts the member.
func TestVotesUnderALaterCertificateOfTheFirstRound(t *testing.T) {
	m := newFFMember(t, false, 19)
	m.record(26, m.commits[4])
	m.start()
	defer m.stop(false)
	head, below := m.chain[4], m.chain[3].Hash()
	m.adopt(27, below)
	if v := m.verdicts(m.chain[5].Hash()); v == ([3]headVerdict{}) {
		t.Fatal("a block without a known link is allowed")
	}
	if m.e.mu.Lock(); len(m.e.ch.later.holds) != 1 {
		m.e.mu.Unlock()
		t.Fatal("no hold")
	}
	m.e.mu.Unlock()
	if m.propose(ffHeader(t, 4, below, 60, nil), func(v ViewNumber) QuorumCertificate { return m.adopt(v, below) }) {
		t.Fatal("a vote for a block beside the head")
	}
	if m.propose(ffHeader(t, 5, head.Hash(), 61, nil), func(ViewNumber) QuorumCertificate { return m.commits[4] }) {
		t.Fatal("a vote for a justify below the lock")
	}
	if m.s.SafetyHalted() {
		t.Fatal("halted by a certificate of the first round")
	}
	if !m.propose(ffHeader(t, 5, head.Hash(), 62, nil), func(v ViewNumber) QuorumCertificate { return m.adopt(v, head.Hash()) }) {
		t.Fatal("no vote for a block on the head with a justify at the lock")
	}
	qc := p1CommitQC(t, m.setup, csStartIdentity, 27, below)
	_ = m.e.TakeCommitQC(&qc, "test")
	if !m.s.SafetyHalted() || !strings.Contains(m.haltFile(), "view 27") {
		t.Fatalf("halted %v, file %q", m.s.SafetyHalted(), m.haltFile())
	}
}

// Both certificates come before a stop, the headers that show it after the start.
func TestLaterCertificateAfterARestart(t *testing.T) {
	for _, crash := range []bool{true, false} {
		for _, proof := range []string{"a", "b", "c", "d", "d, the same height", "c, the block itself"} {
			t.Run(fmt.Sprintf("%s/crash=%v", proof, crash), func(t *testing.T) {
				m := newFFMember(t, false, 19)
				m.record(26, m.commits[4])
				m.start()
				defer func() { m.stop(false) }()
				k, b := types.Hash{0xCC}, m.chain[6].Hash()
				var headers []*block.Header
				switch proof {
				case "a":
					k, headers = m.chain[7].Hash(), []*block.Header{m.chain[7]}
				case "b":
					other := ffHeader(t, 5, types.Hash{0xCD}, 28, nil)
					k, headers = other.Hash(), []*block.Header{other, m.chain[6], m.chain[5]}
				case "c":
					headers = []*block.Header{m.chain[6], m.chain[5]}
				case "d", "d, the same height": // no header between; b's comes last
					num := uint64(8)
					if proof != "d" {
						num = 6
					}
					other := ffHeader(t, num, types.Hash{0xCD}, 28, nil)
					k, headers = other.Hash(), []*block.Header{other, m.chain[6]}
				default:
					b = m.chain[4].Hash()
				}
				take := func(view ViewNumber, h types.Hash) {
					qc := p1CommitQC(t, m.setup, csStartIdentity, view, h)
					_ = m.e.TakeCommitQC(&qc, "test")
				}
				take(29, k)
				if len(headers) != 0 {
					take(40, b)
				}
				if m.s.SafetyHalted() {
					t.Fatal("halted before")
				}
				m.stop(crash)
				m.start()
				if m.s.SafetyHalted() {
					t.Fatal("halted by the start")
				}
				if len(headers) == 0 {
					take(40, b)
				}
				for _, h := range headers {
					m.headers(h)
					_, _, _ = m.e.WaitsForCommit()
				}
				halted := func(when string) {
					t.Helper()
					body := m.haltFile()
					for _, want := range []string{k.Hex(), b.Hex(), haltStays, `"fork_evidence"`} {
						if !m.s.SafetyHalted() || !strings.Contains(body, want) {
							t.Fatalf("%s: halted %v, no %q in %q", when, m.s.SafetyHalted(), want, body)
						}
					}
				}
				halted("the evidence is whole")
				m.stop(false)
				path := SafetyHaltFilePath(m.haltDir)
				if err := os.Rename(path, path+".moved"); err != nil {
					t.Fatal(err)
				}
				m.start()
				_, _, _ = m.e.WaitsForCommit()
				halted("the file was moved away")
			})
		}
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"slices"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// No certificate covers the marker, whose header names view 400 and whose commit is of view
// 405. A commit of a view between the two holds the votes, without a halt, and all that can
// end it is asked for. The marker's certificate ends the wait. When the header of the commit
// shows it beside the chain then, the member halts.
func TestCommitWhileNoCertificateCoversTheMarker(t *testing.T) {
	k, next := wcBlock(0xB0, 20), wcBlock(0xA0, 41)
	r, halts := lateRig(t, 30)
	r.forgetMarker()
	r.commit(k, 402)
	r.want("it came", next, headWait, 0, types.Hash{})
	r.a.e.compareLateCommits()
	if need := r.needs(); !slices.Contains(need, k) || !slices.Contains(need, wcBlock(0xA0, 29)) {
		t.Fatalf("asked for %x, want the commit's header and the first one missing below the marker", need)
	}
	said := func(ago time.Duration) bool {
		r.a.e.mu.Lock()
		defer r.a.e.mu.Unlock()
		r.a.e.ch.unknown.since = time.Now().Add(-ago)
		return r.a.e.sayUnknownMarker()
	}
	if said(0) || r.a.e.asksForMarkerView() {
		t.Fatal("at once: a pull may be on its way")
	}
	if said(commitAskInterval) || !r.a.e.asksForMarkerView() {
		t.Fatal("a round later the peers are asked for a certificate")
	}
	if !said(holdLogEvery) {
		t.Fatal("not said")
	}
	r.want("still", next, headWait, 0, types.Hash{})
	if len(*halts) != 0 {
		t.Fatalf("halted: %v", *halts)
	}

	r.commit(wcBlock(0xA0, 40), 405)
	r.want("the marker's certificate came", next, headAllow, 1, types.Hash{})
	if r.needs(); r.a.e.asksForMarkerView() {
		t.Fatal("still asks for a certificate")
	}
	r.header(wcBlock(0xA0, 13), 13, wcBlock(0xA0, 12))
	r.grow(0xA0, wcBlock(0xA0, 13), 14, 29)
	r.header(k, 20, wcBlock(0xA0, 19))
	r.want("beside the chain", next, headWait, 1, k)
	if len(*halts) != 1 {
		t.Fatalf("halts %v", *halts)
	}
}

// A later commit whose headers lead down to the marker covers it with its view. As long as
// they do not, it does not.
func TestLaterCommitCoversTheMarker(t *testing.T) {
	k, x, child := types.Hash{0xCC}, wcBlock(0xA0, 43), wcBlock(0xA0, 44)
	r, halts := lateRig(t, 30)
	r.forgetMarker()
	r.commit(k, 402)
	r.header(x, 43, wcBlock(0xA0, 42))
	r.header(child, 44, x)
	r.commit(x, 450)
	r.want("a header between is missing", child, headWait, 1, types.Hash{})
	r.header(wcBlock(0xA0, 42), 42, wcBlock(0xA0, 41))
	r.want("linked", child, headAllow, 1, types.Hash{})
	r.commit(types.Hash{0xCD}, 460)
	r.want("a commit of a later view than that", child, headWait, 2, types.Hash{})
	if len(*halts) != 0 {
		t.Fatalf("halted: %v", *halts)
	}
}

// A member that joined from a snapshot at block 4. The certificate it was installed with
// covers its marker. The view that an older install recorded for the vote floor does not, as
// nothing here shows which block it is of.
func TestCommitAtAMemberFromASnapshot(t *testing.T) {
	type install struct {
		q      uint64
		anchor int // height of the block of the certificate stored, 0: none
		wrong  bool
	}
	for _, tc := range []struct {
		name string
		install
		view ViewNumber // of a commit without a header
		want headVerdict
	}{
		{"older install, the recorded view is above the commit", install{q: 900}, 30, headWait},
		{"the certificate is above the commit", install{q: 40, anchor: 5}, 30, headAllow},
		{"it names a later block", install{q: 40, anchor: 7}, 30, headAllow},
		{"the certificate is below the commit", install{q: 40, anchor: 5}, 50, headWait},
		{"the recorded view alone is above the commit", install{q: 900, anchor: 5}, 50, headWait},
		{"its headers do not lead to the marker", install{q: 40, anchor: 7, wrong: true}, 30, headWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFFMember(t, false, 19)
			m.floor = 2000
			m.update(func(tx kv.RwTx) error {
				rawdb.WriteHeader(tx, m.chain[5])
				if err := rawdb.WriteSnapshotPivot(tx, 4, m.chain[5].Hash()); err != nil {
					return err
				}
				return WriteCP1AnchorView(tx, tc.q)
			})
			m.prepare = func(s *Service) {
				s.commitAsk = commitAsk{} // no round compares meanwhile
				if tc.anchor == 0 {
					return
				}
				qc := p1CommitQC(t, m.setup, csStartIdentity, 40, m.chain[tc.anchor].Hash())
				var headers []*block.Header
				for n := tc.anchor; n > 4; n-- {
					if !tc.wrong || n != 6 {
						headers = append(headers, m.chain[n])
					}
				}
				s.SetSnapshotCommit(&qc, headers)
			}
			m.start()
			defer m.stop(false)
			commit := func(h types.Hash, view ViewNumber) {
				m.e.mu.Lock()
				defer m.e.mu.Unlock()
				m.e.noteCommitted(&QuorumCertificate{View: view, BlockHash: h})
			}
			commit(types.Hash{0xCC}, tc.view)
			if v := chVerdict(m.e, m.chain[5].Hash()); v != tc.want {
				t.Fatalf("verdict %v, want %v", v, tc.want)
			}
			if m.s.SafetyHalted() {
				t.Fatal("halted")
			}
		})
	}
}

// A commit of a block between the marker and the block of the snapshot's certificate has its
// place by the headers stored with that: it is no commit of another chain.
func TestCommitBetweenTheMarkerAndTheSnapshotsCertificate(t *testing.T) {
	m := newFFMember(t, false, 19)
	m.floor = 2000
	m.prepare = func(s *Service) {
		s.commitAsk = commitAsk{}
		qc := p1CommitQC(t, m.setup, csStartIdentity, 40, m.chain[7].Hash())
		s.SetSnapshotCommit(&qc, []*block.Header{m.chain[7], m.chain[6], m.chain[5]})
	}
	m.update(func(tx kv.RwTx) error { rawdb.WriteHeader(tx, m.chain[7]); return nil }) // it was proposed again
	m.start()
	defer m.stop(false)
	m.e.mu.Lock()
	m.e.noteCommitted(&QuorumCertificate{View: 30, BlockHash: m.chain[6].Hash()})
	m.e.mu.Unlock()
	m.e.compareLateCommits()
	if v := chVerdict(m.e, m.chain[7].Hash()); v != headAllow || m.s.SafetyHalted() {
		t.Fatalf("a block on the commit: %v, halted %v", v, m.s.SafetyHalted())
	}
}

// The marker's own certificate is of view 5, X of view 20 stands on it by its headers, and K
// of view 10 has no header here and is not among them: two chains, in whatever order the
// three come. With X alone the marker counts with view 20, and K is kept without a hold.
// When the marker's own certificate comes last, K is compared at once.
func TestOwnCertificateOfTheMarkerCountsBeforeALaterOne(t *testing.T) {
	m, x, next, k := wcBlock(0xA0, 1), wcBlock(0xA0, 3), wcBlock(0xA0, 4), types.Hash{0xCC}
	for _, order := range []string{"mxk", "mkx", "xmk", "kmx", "xkm", "kxm"} {
		t.Run(order, func(t *testing.T) {
			r, halts := newWaitingRig(t), 0
			r.a.e.setForkHalt(func(string) { halts++ })
			r.grow(0xA0, m, 2, 4)
			for i, c := range order {
				if i == 2 && c == 'm' {
					r.want("only a later certificate covers the marker", next, headAllow, 1, types.Hash{})
					if c, ok := r.entry(k); !ok || !c.late || halts != 0 {
						t.Fatalf("kept %v: %+v, %d halts", ok, c, halts)
					}
				}
				switch c {
				case 'm':
					r.commit(m, 5)
				case 'x':
					r.commit(x, 20)
				case 'k':
					r.commit(k, 10)
				}
			}
			if halts != 1 { // before any vote is asked about
				t.Fatalf("%d halts", halts)
			}
			r.want("two chains", next, headWait, 1, k)
		})
	}
}

// Of several certificates of the marker's block the lowest view counts, whichever comes
// first.
func TestLowestViewOfTheMarkersCertificates(t *testing.T) {
	m := wcBlock(0xA0, 1)
	for _, views := range [][]ViewNumber{{5, 12}, {12, 5}, {12, 5, 9}} {
		r := newWaitingRig(t)
		for _, v := range views {
			r.commit(m, v)
		}
		r.a.e.mu.Lock()
		got, both := r.a.e.markerCommitView(), r.a.e.ch.commits.views[m]
		r.a.e.mu.Unlock()
		if got != 5 || both != (commitViews{5, 12}) {
			t.Fatalf("%v: the marker counts with %d, kept %+v", views, got, both)
		}
	}
}

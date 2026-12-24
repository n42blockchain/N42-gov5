// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

func (m *ffMember) take(view ViewNumber, h types.Hash) {
	m.t.Helper()
	qc := p1CommitQC(m.t, m.setup, csStartIdentity, view, h)
	_ = m.e.TakeCommitQC(&qc, "test") // an older one may be no news to the engine
}

// The head has certificates of views 21 and 30 and the member starts again. Another commit of
// view 27, without a header, halts it by these two at once, with either form of the vote
// store. A record without the list, as before there was one, or with one that is not readable
// is an ordinary start. The halt then comes from the round that follows the headers of the
// head down to the block below it, which was committed in view 20.
func TestHeadCommittedTwiceAcrossARestart(t *testing.T) {
	k := types.Hash{0xCC}
	for _, separate := range []bool{false, true} {
		for _, list := range []string{"kept", "missing", "empty", "not readable"} {
			t.Run(fmt.Sprintf("%s/separate=%v", list, separate), func(t *testing.T) {
				m := newFFMember(t, separate, 19)
				m.record(26, m.commits[4])
				m.start()
				defer func() { m.stop(false) }()
				m.take(21, m.chain[4].Hash())
				m.take(30, m.chain[4].Hash())
				if list != "kept" {
					m.e.kept.Store(&[]QuorumCertificate{}) // the next records have none
				}
				m.stop(false)
				if list != "kept" {
					change := func(tx kv.RwTx) error {
						switch list {
						case "missing":
							return tx.Delete(modules.HotStuffState, keptCommitsKey)
						case "empty":
							return tx.Put(modules.HotStuffState, keptCommitsKey, []byte{keptCommitsVersion})
						}
						return tx.Put(modules.HotStuffState, keptCommitsKey, []byte{9, 9, 9})
					}
					m.update(change)
					if separate {
						m.updateVotes(change)
					}
				}
				m.start()
				if m.s.SafetyHalted() {
					t.Fatal("halted by the start")
				}
				m.take(27, k)
				_, _, _ = m.e.WaitsForCommit()
				if list == "kept" != strings.Contains(m.haltFile(), "a later certificate is not above") { // the other proof may have come already
					t.Fatalf("file %q", m.haltFile())
				}
				m.e.compareLateCommits()
				if !m.s.SafetyHalted() || !strings.Contains(m.haltFile(), k.Hex()) {
					t.Fatalf("halted %v, file %q", m.s.SafetyHalted(), m.haltFile())
				}
			})
		}
	}
}

// Views 21 and 27 before the stop, 30 after it. The record alone has these.
func TestHeadCommittedAgainAfterARestart(t *testing.T) {
	m := newFFMember(t, false, 19)
	m.record(26, m.commits[4])
	m.start()
	defer func() { m.stop(false) }()
	m.take(27, types.Hash{0xCC})
	m.stop(true)
	m.start()
	if m.s.SafetyHalted() {
		t.Fatal("halted by the start")
	}
	m.take(30, m.chain[4].Hash())
	if _, _, _ = m.e.WaitsForCommit(); !m.s.SafetyHalted() {
		t.Fatal("not halted")
	}
}

// Only certificates that verify are on the list, on disk and again when it is read. It is
// bounded, and what the marker has passed goes.
func TestKeptCommits(t *testing.T) {
	r := newWaitingRig(t)
	e := r.a.e
	views := func() (all []ViewNumber) {
		if l := e.kept.Load(); l != nil {
			for _, qc := range *l {
				all = append(all, qc.View)
			}
		}
		return all
	}
	r.commit(types.Hash{0xEE}, 40) // without signatures
	if got := views(); len(got) != 0 {
		t.Fatalf("kept %v", got)
	}
	note := func(view ViewNumber, h types.Hash) QuorumCertificate {
		qc := p1CommitQC(t, r.a.setup, p1TestIdentity, view, h)
		e.mu.Lock()
		e.noteCommitted(&qc)
		e.mu.Unlock()
		return qc
	}
	low := wcBlock(0xA0, 2)
	for _, v := range []ViewNumber{50, 60, 55, 70} { // 55 is between, 60 no longer the highest
		note(v, low)
	}
	if got := fmt.Sprint(views()); got != "[50 70]" {
		t.Fatalf("of one block: %s", got)
	}
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 3)
	r.chain.commit(wcBlock(0xA0, 3))
	note(80, wcBlock(0xA0, 3))
	if got := fmt.Sprint(views()); got != "[80]" {
		t.Fatalf("passed: %s", got)
	}
	for i := range maxKeptCommits + 5 {
		note(100+ViewNumber(i), types.Hash{0xE0, byte(i)})
	}
	got := views()
	if len(got) != maxKeptCommits || got[0] != 80 || got[len(got)-1] != 100+maxKeptCommits+4 {
		t.Fatalf("bounded: %v", got)
	}

	enc, err := encodeKeptCommits(*e.kept.Load())
	if err != nil {
		t.Fatal(err)
	}
	certs, err := decodeKeptCommits(enc)
	if err != nil || len(certs) != maxKeptCommits {
		t.Fatalf("%d read back, %v", len(certs), err)
	}
	for _, bad := range [][]byte{enc[:len(enc)-1], append([]byte{2}, enc[1:]...), {1, 9}, append(enc[:len(enc):len(enc)], 0)} {
		if _, err := decodeKeptCommits(bad); err == nil {
			t.Fatalf("%d bytes are read", len(bad))
		}
	}
	certs[0].View++ // its signatures are not of this view
	again, _ := newP1Engine(t, r.a.setup, 0)
	again.SetCommittedChain(r.chain)
	before := again.LockedQC().View
	again.setKeptCommits(certs)
	again.noteKeptCommits()
	if n := len(*again.kept.Load()); n != maxKeptCommits-1 {
		t.Fatalf("%d of %d are taken", n, maxKeptCommits)
	}
	again.mu.Lock()
	last := again.roundState.LastCommittedQC().View
	again.mu.Unlock()
	if again.LockedQC().View != before || last != 0 {
		t.Fatalf("lock of view %d, last commit of view %d", again.LockedQC().View, last)
	}
}

// The list is full of commits of earlier views than the marker's, which hold no vote, and of
// later ones. The one between them that holds the votes stays, and so does the marker's: a
// member that starts with the list holds the votes for it, also when two stores together have
// more than the bound.
func TestCommitThatHoldsVotesStaysOnTheList(t *testing.T) {
	r, _ := lateRig(t, 30) // the marker is at height 40, nothing below 30 can be compared
	e, marker, k := r.a.e, wcBlock(0xA0, 40), types.Hash{0xCC}
	note := func(view ViewNumber, h types.Hash) QuorumCertificate {
		qc := p1CommitQC(t, r.a.setup, p1TestIdentity, view, h)
		e.mu.Lock()
		e.noteCommitted(&qc)
		e.mu.Unlock()
		return qc
	}
	all := []QuorumCertificate{note(405, marker)}
	for i := range 40 {
		all = append(all, note(200+ViewNumber(i), types.Hash{0xE0, byte(i)}))
	}
	all = append(all, note(500, k))
	for i := range 40 {
		all = append(all, note(600+ViewNumber(i), types.Hash{0xE1, byte(i)}))
	}
	check := func(what string, e *ConsensusEngine) {
		t.Helper()
		list, late := *e.kept.Load(), 0
		has := func(h types.Hash) bool {
			return slices.ContainsFunc(list, func(qc QuorumCertificate) bool { return qc.BlockHash == h })
		}
		for _, qc := range list {
			if qc.View < 400 {
				late++
			}
		}
		if len(list) != maxKeptCommits || !has(k) || !has(marker) || late != maxKeptCommits-42 {
			t.Fatalf("%s: %d kept, the commit %v, the marker's %v, %d of earlier views", what, len(list), has(k), has(marker), late)
		}
	}
	check("running", e)

	for what, certs := range map[string][]QuorumCertificate{"started": *e.kept.Load(), "started with two stores": all} {
		again, _ := newP1Engine(t, r.a.setup, 0)
		again.SetCommittedChain(r.chain)
		again.setKeptCommits(slices.Clone(certs))
		check(what, again)
		again.noteKeptCommits()
		again.mu.Lock()
		held := again.heldCommit(k)
		again.mu.Unlock()
		if v := chVerdict(again, wcBlock(0xA0, 41)); v != headWait || !held {
			t.Fatalf("%s: verdict %v, the commit is held %v", what, v, held)
		}
	}
}

// Two kept commits of one view for two blocks halt the member at the start, with no header of
// either block and no evidence on disk. Two of two views do not.
func TestTwoKeptCommitsOfOneViewHaltAStart(t *testing.T) {
	for _, separate := range []bool{false, true} {
		for _, views := range [][2]ViewNumber{{30, 30}, {30, 31}} {
			t.Run(fmt.Sprintf("separate=%v/views=%v", separate, views), func(t *testing.T) {
				m := newFFMember(t, separate, 19)
				m.record(26, m.commits[4])
				m.start()
				defer func() { m.stop(false) }()
				m.stop(false)
				a, b := types.Hash{0xCC}, types.Hash{0xCD}
				list, err := encodeKeptCommits([]QuorumCertificate{
					p1CommitQC(t, m.setup, csStartIdentity, views[0], a), p1CommitQC(t, m.setup, csStartIdentity, views[1], b)})
				if err != nil {
					t.Fatal(err)
				}
				write := func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, keptCommitsKey, list) }
				m.update(write)
				if separate {
					m.updateVotes(write)
				}
				m.start()
				if views[0] != views[1] {
					if m.s.SafetyHalted() {
						t.Fatal("halted by commits of two views")
					}
					return
				}
				m.wait("the halt with its evidence", func() bool { return m.s.SafetyHalted() && len(m.evidence()) != 0 && m.haltFile() != "" })
				m.haltedBy(a, b)
			})
		}
	}
}

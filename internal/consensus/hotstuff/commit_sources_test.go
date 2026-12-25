// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// csChain is genesis with the blocks of views 18, 19, 20 on each other, the blocks
// 0xB1 beside 19 and 0xB2 on it, and no marker.
func csChain() *fakeCommittedChain {
	c := newFakeCommittedChain(p1TestIdentity.GenesisHash)
	c.add(aaHash(18), p1TestIdentity.GenesisHash)
	c.add(aaHash(19), aaHash(18))
	c.add(aaHash(20), aaHash(19))
	c.add(types.Hash{0xB1}, aaHash(18))
	c.add(types.Hash{0xB2}, types.Hash{0xB1})
	c.atGenesis = false
	return c
}

func waitsForCommit(t *testing.T, e *ConsensusEngine) bool {
	t.Helper()
	waits, _, conflict := e.WaitsForCommit()
	if conflict != nil {
		t.Fatalf("conflict: %v", conflict)
	}
	return waits
}

// The marker cannot be read: the verified commit of the record stands in, with one
// error line, and nobody waits. The higher one of two sources counts.
func TestUnreadableMarkerBesideAVerifiedCommit(t *testing.T) {
	e, _ := newP1Engine(t, newTestSetup(t, 4), 0)
	c := csChain()
	e.SetCommittedChain(c)
	c.headErr = errMarkerUnreadable
	e.mu.Lock()
	e.noteRestartCommitted(&QuorumCertificate{View: 19, BlockHash: aaHash(19)})
	e.mu.Unlock()
	want := func(what string, h types.Hash, v headVerdict) {
		t.Helper()
		if got := chVerdict(e, h); got != v {
			t.Fatalf("%s: %v, want %v", what, got, v)
		}
	}
	for range 2 {
		want("on the verified commit", aaHash(20), headAllow)
		want("beside it", types.Hash{0xB2}, headRefuse)
	}
	if e.ch.src.markerErr == "" || waitsForCommit(t, e) {
		t.Fatalf("reported %q, waits %v", e.ch.src.markerErr, waitsForCommit(t, e))
	}
	c.headErr = nil
	c.commit(aaHash(18)) // readable, and lower than the verified one
	want("beside the higher source", types.Hash{0xB2}, headRefuse)
	c.commit(aaHash(20)) // and higher
	want("below the marker, beside it", types.Hash{0xB1}, headRefuse)
	c.headErr = errors.New("lost again")
	want("the verified commit is still known", types.Hash{0xB2}, headRefuse)
}

// The marker passed the highest commit, a lower one on its chain comes late and has no
// header yet; then the marker is lost. The highest one stands in, not the late one.
func TestTheHighestCommitStandsInForALostMarker(t *testing.T) {
	e, _ := newP1Engine(t, newTestSetup(t, 4), 0)
	c := csChain()
	c.commit(aaHash(20))
	e.SetCommittedChain(c)
	note := func(v ViewNumber) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.noteCommitted(&QuorumCertificate{View: v, BlockHash: aaHash(v)})
	}
	note(20)
	if v := chVerdict(e, aaHash(20)); v != headAllow {
		t.Fatalf("on the marker: %v", v)
	}
	c.setHead(aaHash(18)) // lowered: the late one is above it and takes the place
	note(19)
	chVerdict(e, aaHash(20))
	c.headErr = errMarkerUnreadable
	beside := types.Hash{0xB3}
	c.add(beside, aaHash(19))
	for range 3 {
		if v := chVerdict(e, beside); v == headAllow {
			t.Fatal("a block beside the highest commit is allowed")
		}
	}
	if v := chVerdict(e, aaHash(20)); v != headAllow || e.ch.aboveMarker != aaHash(20) {
		t.Fatalf("the highest commit: %v, above the marker %x", v, e.ch.aboveMarker[:3])
	}
}

// No source on a chain with blocks: the member waits. An old CommitQC of a peer
// ends the wait when the lock is not above it (a), or when the lock's block
// descends from its block (b). Two chains are a conflict.
func TestAnOldCommitQCEndsTheWait(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lock     ViewNumber // 0: genesis
		lockOn   types.Hash
		entry    types.Hash // the block of an entry certificate of view 20
		commit   ViewNumber
		missing  types.Hash // a header that is not here
		ends     bool
		conflict bool
		wantLock ViewNumber
		unsigned bool // the signatures of the lock are not good
		held     bool // two chains, by a certificate of the first round: the votes wait
	}{
		{name: "a: above the lock", lock: 18, lockOn: aaHash(18), commit: 19, ends: true, wantLock: 19},
		{name: "a: above a genesis lock, header missing", commit: 19, missing: aaHash(19), ends: true, wantLock: 19},
		{name: "a: the lock itself", lock: 19, lockOn: aaHash(19), commit: 19, ends: true, wantLock: 19},
		{name: "b: the lock's block descends", lock: 20, lockOn: aaHash(20), commit: 18, ends: true, wantLock: 20},
		{name: "b: the lock on the same block", lock: 20, lockOn: aaHash(19), commit: 19, ends: true, wantLock: 20},
		{name: "neither: another chain", lock: 20, lockOn: types.Hash{0xB2}, commit: 19, held: true, wantLock: 20},
		{name: "neither: the same view, another block", lock: 19, lockOn: types.Hash{0xB1}, commit: 19, conflict: true, wantLock: 19},
		{name: "neither: another chain, by a lock that does not verify", lock: 20, lockOn: types.Hash{0xB2}, commit: 19, wantLock: 20, unsigned: true},
		{name: "neither: the same view, by a lock that does not verify", lock: 19, lockOn: types.Hash{0xB1}, commit: 19, wantLock: 19, unsigned: true},
		{name: "neither: the lock's header is missing", lock: 20, lockOn: aaHash(20), commit: 19, missing: aaHash(20), wantLock: 20},
		{name: "a: an entry certificate without its block is no lock", entry: aaHash(20), commit: 19, missing: aaHash(20), ends: true, wantLock: 19},
		{name: "b: the entry certificate's block descends", entry: aaHash(20), commit: 19, ends: true, wantLock: 19},
		{name: "neither: the entry certificate is on another chain", entry: types.Hash{0xB2}, commit: 19, held: true, wantLock: 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := aaNew(t, 0, 21, 1)
			c := csChain()
			kept := c.headers[tc.missing]
			delete(c.headers, tc.missing)
			a.e.SetCommittedChain(c)
			a.e.mu.Lock()
			if tc.lock != 0 {
				lock := p1VoteQC(t, a.setup, p1TestIdentity, tc.lock, tc.lockOn)
				if tc.unsigned {
					lock.AggregateSignature = p1VoteQC(t, a.setup, p1TestIdentity, 7, tc.lockOn).AggregateSignature
				}
				a.e.roundState.UpdateLockedQC(&lock)
			}
			if tc.entry != (types.Hash{}) {
				entry := p1VoteQC(t, a.setup, p1TestIdentity, 20, tc.entry)
				a.e.entryQC = &entry
			}
			a.e.mu.Unlock()
			if v := chVerdict(a.e, aaHash(20)); v != headWait || !waitsForCommit(t, a.e) {
				t.Fatalf("without a source: %v, want wait", v)
			}
			q := a.commitQC(tc.commit)
			bad := q.Clone()
			bad.View++
			if err := a.e.TakeCommitQC(&bad, "test"); err == nil || !waitsForCommit(t, a.e) {
				t.Fatalf("a certificate that does not verify: %v", err)
			}
			prep := a.prepareQC(tc.commit)
			if err := a.e.TakeCommitQC(&prep, "test"); err == nil || !waitsForCommit(t, a.e) {
				t.Fatalf("a Round-1 certificate: %v", err)
			}
			if err := a.e.TakeCommitQC(&q, "test"); err != nil {
				t.Fatal(err)
			}
			waits, need, conflict := a.e.WaitsForCommit()
			if waits == tc.ends || (conflict != nil) != tc.conflict {
				t.Fatalf("waits %v, conflict %v", waits, conflict)
			}
			if s := a.state(); s.Lock != tc.wantLock {
				t.Fatalf("lock %d, want %d", s.Lock, tc.wantLock)
			}
			if tc.ends {
				return
			}
			if v := chVerdict(a.e, aaHash(20)); v != headWait {
				t.Fatalf("while it waits: %v", v)
			}
			if tc.conflict {
				var ce *consensus.ConflictingCommitError
				if !errors.As(conflict, &ce) || ce.Target != q.BlockHash {
					t.Fatalf("conflict %v", conflict)
				}
				return
			}
			if tc.held != (len(a.e.ch.later.holds) != 0) {
				t.Fatalf("holds %+v", a.e.ch.later.holds)
			}
			if tc.unsigned || tc.held {
				if len(need) != 0 {
					t.Fatalf("needs %x", need)
				}
				return
			}
			if len(need) != 1 || need[0] != tc.missing {
				t.Fatalf("needs %x, want %x", need, tc.missing)
			}
			c.headers[tc.missing] = kept
			if waitsForCommit(t, a.e) || chVerdict(a.e, aaHash(20)) != headAllow {
				t.Fatal("the header came and the member still waits")
			}
		})
	}
}

// Every road a CommitQC takes ends the wait, a reply below the view too.
func TestEveryRoadEndsTheWait(t *testing.T) {
	roads := map[string]func(*aaEnv, QuorumCertificate) error{
		"decide": func(a *aaEnv, q QuorumCertificate) error {
			return p1Deliver(a.e, MsgDecide, &Decide{View: q.View, BlockHash: q.BlockHash, CommitQC: q})
		},
		"timeout": func(a *aaEnv, q QuorumCertificate) error {
			return am38Deliver(a.t, a.e, a.timeout(a.e.CurrentView(), a.other(-1), q))
		},
		"view_cert": func(a *aaEnv, q QuorumCertificate) error {
			bad := q.Clone()
			bad.BlockHash[5] ^= 1
			if _, err := a.e.AcceptViewCert(vcQCBody(a.t, ViewReportKindQCCommit, bad), 21); !ViewCertPenalizes(err) {
				a.t.Fatalf("a reply that does not verify: %v", err)
			}
			if _, err := a.e.AcceptViewCert(vcQCBody(a.t, ViewReportKindQCCommit, q), 21); !errors.Is(err, ErrViewCertLow) {
				a.t.Fatalf("a low reply: %v", err)
			}
			return nil
		},
		"view_cert TC": func(a *aaEnv, q QuorumCertificate) error {
			tc := p1TC(a.t, a.setup, 19, q)
			_, err := a.e.AcceptViewCert(vcTCBody(a.t, tc), 21)
			if !errors.Is(err, ErrViewCertLow) {
				a.t.Fatalf("a low TC: %v", err)
			}
			return nil
		},
	}
	for name, road := range roads {
		t.Run(name, func(t *testing.T) {
			a := aaNew(t, 0, 21, 1)
			a.e.SetCommittedChain(csChain())
			a.e.mu.Lock()
			lock := a.prepareQC(20)
			a.e.roundState.UpdateLockedQC(&lock)
			a.e.mu.Unlock()
			if !waitsForCommit(t, a.e) {
				t.Fatal("precondition: it waits")
			}
			if err := road(a, a.commitQC(19)); err != nil {
				t.Fatal(err)
			}
			if s := a.state(); waitsForCommit(t, a.e) || s.Lock != 20 || s.View != 21 {
				t.Fatalf("waits %v, state %+v", waitsForCommit(t, a.e), s)
			}
			committedOnce(t, a.outs(), aaHash(19))
		})
	}
}

// csFleet is seven profile 1 members in view, each on its own csChain.
type csFleet struct {
	t       *testing.T
	setup   *testSetup
	view    ViewNumber
	engines []*ConsensusEngine
	chains  []*fakeCommittedChain
	outs    []chan EngineOutput
}

func newCSFleet(t *testing.T, view ViewNumber) *csFleet {
	f := &csFleet{t: t, setup: newTestSetup(t, 7), view: view}
	for i := range 7 {
		e, out := newP1Engine(t, f.setup, i)
		c := csChain()
		e.SetCommittedChain(c)
		e.mu.Lock()
		if err := e.advanceToView(view); err != nil {
			t.Fatal(err)
		}
		e.mu.Unlock()
		f.engines, f.chains, f.outs = append(f.engines, e), append(f.chains, c), append(f.outs, out)
	}
	return f
}

func (f *csFleet) qc(commit bool, view ViewNumber, h types.Hash) QuorumCertificate {
	msg := H2V4VoteSigningMessage(p1TestIdentity, view, h)
	if commit {
		msg = H2V4CommitSigningMessage(p1TestIdentity, view, h, types.Hash{})
	}
	if view < f.view {
		for _, e := range f.engines[:min(5, len(f.engines))] { // the record of a signer
			signedUpTo(e, view)
		}
	}
	return p1QC(f.t, f.setup.keys, f.setup.vs, view, h, msg, 0, 1, 2, 3, 4)
}

func (f *csFleet) lock(i int, qc QuorumCertificate) {
	e := f.engines[i]
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roundState.UpdateLockedQC(&qc)
}

func (f *csFleet) leader() int { return int(f.engines[0].LeaderForView(f.view, f.setup.vs)) }

// propose hands member i the leader's proposal of h on parent, with the block, and
// returns the number of its Round-1 votes.
func (f *csFleet) propose(i int, h, parent types.Hash, justify QuorumCertificate) int {
	e := f.engines[i]
	f.chains[i].add(h, parent)
	drainOutputs(f.outs[i])
	_ = p1Deliver(e, MsgProposal, p1Proposal(f.setup, p1TestIdentity, f.view, h, justify, f.leader()))
	e.noteProfile1HeaderView(h, f.view)
	p1Event(f.t, e, EventBlockImported, parent, types.Hash{})
	p1Executed(f.t, e, h, parent)
	p1Event(f.t, e, EventBlockChecked, h, parent)
	return p1Votes(f.outs[i], MsgVote)
}

// Three of seven start without a source while the others are too few for a quorum.
// One old CommitQC lets them vote, and the fleet commits.
func TestThreeOfSevenWithoutASourceGoOn(t *testing.T) {
	f := newCSFleet(t, 21)
	without := map[int]bool{}
	for i := 0; len(without) < 3; i++ {
		if i != f.leader() {
			without[i] = true
		}
	}
	lock, y := f.qc(false, 20, aaHash(20)), types.Hash{0xD1}
	votes := 1 // the leader's own
	for i, e := range f.engines {
		f.lock(i, lock)
		if !without[i] {
			f.chains[i].commit(aaHash(19))
		}
		if waitsForCommit(t, e) != without[i] {
			t.Fatalf("precondition: member %d", i)
		}
		if i != f.leader() {
			votes += f.propose(i, y, aaHash(20), lock)
		}
	}
	if votes != 4 {
		t.Fatalf("%d votes with three members waiting, want 4", votes)
	}
	old := f.qc(true, 18, aaHash(18))
	for i := range without {
		if err := f.engines[i].TakeCommitQC(&old, "test"); err != nil {
			t.Fatal(err)
		}
		f.engines[i].RecheckCommittedHeadWaits()
		votes += p1Votes(f.outs[i], MsgVote)
	}
	if votes != 7 {
		t.Fatalf("%d votes, want 7", votes)
	}
	pqc, commits := f.qc(false, 21, y), 0
	for i, e := range f.engines {
		if i == f.leader() {
			continue
		}
		if err := p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: 21, BlockHash: y, QC: pqc}); err != nil {
			t.Fatal(err)
		}
		commits += p1Votes(f.outs[i], MsgCommitVote)
	}
	if commits != 6 {
		t.Fatalf("%d commit votes, want 6", commits)
	}
}

// An old CommitQC ends the wait of member 2 and does not lower its lock: it goes on
// refusing a block beside the lock's block. The second case is the check that the
// lock decides here.
func TestTheLockStaysAboveAnOldCommitQC(t *testing.T) {
	for _, lowered := range []bool{false, true} {
		t.Run(fmt.Sprintf("lowered=%v", lowered), func(t *testing.T) {
			view := ViewNumber(22)
			f := newCSFleet(t, view)
			for f.leader() < 5 {
				view++
				f = newCSFleet(t, view)
			}
			c19, beside := f.qc(true, 19, aaHash(19)), types.Hash{0xD2}
			votes := 2 // of the faulty members
			for i := range 5 {
				if i >= 2 && !(lowered && i == 2) {
					f.lock(i, f.qc(false, 20, aaHash(20)))
				} else {
					f.lock(i, c19)
				}
				if i != 2 {
					f.chains[i].commit(aaHash(19))
				} else if !waitsForCommit(t, f.engines[i]) {
					t.Fatal("precondition: member 2 waits")
				} else if err := f.engines[i].TakeCommitQC(&c19, "test"); err != nil {
					t.Fatal(err)
				}
				if waitsForCommit(t, f.engines[i]) {
					t.Fatalf("member %d waits", i)
				}
				votes += f.propose(i, beside, aaHash(19), c19)
			}
			want := 4
			if lowered {
				want = 5
			}
			if votes != want || f.setup.vs.QuorumSize() != 5 {
				t.Fatalf("%d votes, want %d", votes, want)
			}
		})
	}
}

// The lock that ended the wait is on disk before the commit vote leaves; if it
// cannot be written, no vote does.
func TestNoCommitVoteWithoutTheLockOnDisk(t *testing.T) {
	for _, fails := range []bool{false, true} {
		setup := newTestSetup(t, 4)
		e, out := newP1Engine(t, setup, 0)
		v := ViewNumber(21)
		for e.LeaderForView(v, setup.vs) == 0 {
			v++
		}
		j := &dbVoteJournal{db: memdb.NewTestDB(t)}
		e.SetVoteJournal(j)
		e.mu.Lock()
		if err := e.advanceToView(v); err != nil {
			t.Fatal(err)
		}
		e.mu.Unlock()
		c := csChain()
		e.SetCommittedChain(c)
		waitsForCommit(t, e)
		q := p1CommitQC(t, setup, p1TestIdentity, 19, aaHash(19))
		if err := e.TakeCommitQC(&q, "test"); err != nil || e.LockedQC().View != 19 {
			t.Fatalf("lock %d, err %v", e.LockedQC().View, err)
		}
		y := types.Hash{0xD3}
		c.add(y, aaHash(19))
		_ = p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, y, q, int(e.LeaderForView(v, setup.vs))))
		e.noteProfile1HeaderView(y, v)
		p1Event(t, e, EventBlockImported, aaHash(19), types.Hash{})
		p1Executed(t, e, y, aaHash(19))
		p1Event(t, e, EventBlockChecked, y, aaHash(19))
		drainOutputs(out)
		if fails {
			j.fail = errors.New("disk full")
		}
		_ = p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: v, BlockHash: y, QC: p1VoteQC(t, setup, p1TestIdentity, v, y)})
		votes := p1Votes(out, MsgCommitVote)
		if fails {
			if votes != 0 {
				t.Fatal("a commit vote left without its lock on disk")
			}
			continue
		}
		if st := j.load(t); votes != 1 || st.LockedQC.View != v || st.LastCommitVotedView != v {
			t.Fatalf("%d commit votes, record with lock %d and commit vote %d", votes, st.LockedQC.View, st.LastCommitVotedView)
		}
	}
}

// csHeader stores a header at number on parent that carries qc, and returns it.
func csHeader(t *testing.T, db kv.RwDB, number uint64, parent types.Hash, view ViewNumber, qc *QuorumCertificate) types.Hash {
	t.Helper()
	if qc == nil {
		g := GenesisQC()
		qc = &g
	}
	extra, err := BuildHeaderExtra(view, qc)
	if err != nil {
		t.Fatal(err)
	}
	h := &block.Header{Number: uint256.NewInt(number), ParentHash: parent, Difficulty: uint256.NewInt(0),
		BaseFee: uint256.NewInt(0), Extra: extra}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, h)
		return rawdb.WriteCanonicalHash(tx, h.Hash(), number)
	}); err != nil {
		t.Fatal(err)
	}
	return h.Hash()
}

// The marker is lost or damaged, the vote record has no commit: the CommitQC in the
// header of the head is a source at the start. One that does not verify is not.
func TestStoredHeadersAreASource(t *testing.T) {
	for _, tc := range []struct {
		name          string
		marker        []byte
		bad, nextHead bool
		waits         bool
	}{
		{name: "no marker"},
		{name: "a marker of 5 bytes", marker: []byte{1, 2, 3, 4, 5}},
		{name: "a marker without a header", marker: types.Hash{0x99}.Bytes()},
		{name: "the certificate does not verify", bad: true, waits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			s, e := restartedMember(t, setup, &ConsensusState{View: 21, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}, &lineageProducer{})
			g := csHeader(t, s.db, 0, types.Hash{}, 0, nil)
			b1 := csHeader(t, s.db, 1, g, 18, nil)
			q := p1CommitQC(t, setup, p1TestIdentity, 18, b1)
			if tc.bad {
				q.View = 17
			}
			b2 := csHeader(t, s.db, 2, b1, 19, &q)
			if err := s.db.Update(context.Background(), func(tx kv.RwTx) error {
				rawdb.WriteHeadBlockHash(tx, b2)
				if tc.marker != nil {
					return tx.Put(modules.HeadBlockKey, []byte("HotStuffCommittedHead"), tc.marker)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			e.SetCommittedChain(NewDBCommittedChain(context.Background(), s.db))
			if !waitsForCommit(t, e) {
				t.Fatal("precondition: no source yet")
			}
			s.takeStoredCommits()
			if waitsForCommit(t, e) != tc.waits {
				t.Fatalf("waits %v, want %v", !tc.waits, tc.waits)
			}
			want, lock := headAllow, ViewNumber(18)
			if tc.waits {
				want, lock = headWait, 0
			}
			if v := chVerdict(e, b2); v != want || e.LockedQC().View != lock {
				t.Fatalf("%v with lock %d, want %v and %d", v, e.LockedQC().View, want, lock)
			}
		})
	}
}

// The waiting member asks: its peers' certificates are checked, the missing block
// is fetched, and two chains halt it.
func TestTheWaitingMemberAsksItsPeers(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, e := restartedMember(t, setup, &ConsensusState{View: 21, LockedQC: p1VoteQC(t, setup, p1TestIdentity, 20, aaHash(20)),
		LastCommittedQC: GenesisQC()}, &lineageProducer{})
	c := csChain()
	delete(c.headers, aaHash(20))
	e.SetCommittedChain(c)
	var answers []TipCommitQC
	asked, fetched, caughtUp := 0, []types.Hash{}, []types.Hash{}
	s.SetCommitQCSource(func(context.Context) []TipCommitQC { asked++; return answers },
		func(h types.Hash, n uint64) { caughtUp = append(caughtUp, h) },
		func(h types.Hash) { fetched = append(fetched, h) })
	bad, good := p1VoteQC(t, setup, p1TestIdentity, 19, aaHash(19)), p1CommitQC(t, setup, p1TestIdentity, 19, aaHash(19))
	answers = []TipCommitQC{{QC: nil}, {QC: &bad, Number: 2}}
	s.askForCommit()
	if asked != 1 || len(caughtUp) != 0 || !waitsForCommit(t, e) {
		t.Fatalf("asked %d, caught up to %x", asked, caughtUp)
	}
	answers = []TipCommitQC{{QC: &good, Number: 2}}
	s.askForCommit()
	s.askForCommit()
	if asked != 3 || len(caughtUp) == 0 || caughtUp[0] != aaHash(19) || len(fetched) != 1 || fetched[0] != aaHash(20) {
		t.Fatalf("asked %d, caught up to %x, fetched %x", asked, caughtUp, fetched)
	}
	c.add(aaHash(20), aaHash(19))
	s.askForCommit()
	s.askForCommit()
	if asked != 3 || waitsForCommit(t, e) || s.SafetyHalted() {
		t.Fatalf("asked %d, waits %v, halted %v", asked, waitsForCommit(t, e), s.SafetyHalted())
	}

	// Two chains: a lock that is a commit too halts it, one of the first round holds its votes.
	for _, commit := range []bool{true, false} {
		lock := p1VoteQC(t, setup, p1TestIdentity, 20, types.Hash{0xB2})
		if commit {
			lock = p1CommitQC(t, setup, p1TestIdentity, 20, types.Hash{0xB2})
		}
		s, e = restartedMember(t, setup, &ConsensusState{View: 21, LockedQC: lock, LastCommittedQC: GenesisQC()}, &lineageProducer{})
		e.SetCommittedChain(csChain())
		s.SetCommitQCSource(func(context.Context) []TipCommitQC { return answers }, nil, nil)
		if s.askForCommit(); s.SafetyHalted() != commit || chVerdict(e, aaHash(20)) != headWait {
			t.Fatalf("the lock is a commit %v: halted %v, verdict %v", commit, s.SafetyHalted(), chVerdict(e, aaHash(20)))
		}
	}
}

// It asks at once at the start, again while it waits, and no more after that.
func TestTheWaitingMemberAsksAtOnceAndAgain(t *testing.T) {
	defer func(d time.Duration) { commitAskInterval = d }(commitAskInterval)
	commitAskInterval = 200 * time.Millisecond
	setup := newTestSetup(t, 4)
	s, e := restartedMember(t, setup, &ConsensusState{View: 21, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}, &lineageProducer{})
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	e.SetCommittedChain(csChain())
	good := p1CommitQC(t, setup, p1TestIdentity, 19, aaHash(19))
	var asked atomic.Int32
	s.SetCommitQCSource(func(context.Context) []TipCommitQC {
		if asked.Add(1) < 3 {
			return nil
		}
		return []TipCommitQC{{QC: &good, Number: 2}}
	}, nil, nil)
	start := time.Now()
	s.startCommitAsk()
	for asked.Load() == 0 && time.Since(start) < 10*time.Second {
		time.Sleep(time.Millisecond)
	}
	first := time.Since(start)
	for waitsForCommit(t, e) && time.Since(start) < 10*time.Second {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(3 * commitAskInterval)
	cancel()
	s.wg.Wait()
	if n := asked.Load(); n != 3 || first >= commitAskInterval {
		t.Fatalf("asked %d times, first after %v", n, first)
	}
}

// commitProducer moves the marker as the chain does.
type commitProducer struct {
	lineageProducer
	db kv.RwDB
}

func (p *commitProducer) CommitToCanonical(h types.Hash) error {
	return p.db.Update(context.Background(), func(tx kv.RwTx) error { return rawdb.WriteHotStuffCommittedHead(tx, h) })
}

// The member learned a commit X whose block was not linked, then a later PrepareQC,
// and crashed: the record names the later block only, as the entry certificate (or,
// its block lost since, as the lock), and that block is not here. At the start it is
// fetched and the peers are asked, and the headers up to it bring X back. A lock
// keeps a fork from a vote meanwhile; an entry certificate is none.
func TestALaterBlockMissingAtTheStart(t *testing.T) {
	for _, isLock := range []bool{false, true} {
		t.Run(fmt.Sprintf("lock=%v", isLock), func(t *testing.T) { laterBlockMissing(t, isLock) })
	}
}

func laterBlockMissing(t *testing.T, isLock bool) {
	const xAt, lockAt = 6, 9
	setup := newTestSetup(t, 4)
	// The headers, made on a database of their own; view = 200 + height.
	other := memdb.NewTestDB(t)
	hashes, extras := []types.Hash{csHeader(t, other, 0, types.Hash{}, 0, nil)}, [][]byte{nil}
	var x QuorumCertificate
	for n := uint64(1); n <= lockAt+1; n++ {
		var qc *QuorumCertificate
		if n > xAt {
			qc = &x // each header above X carries its CommitQC
		}
		h := csHeader(t, other, n, hashes[n-1], ViewNumber(200+n), qc)
		if n == xAt {
			x = p1CommitQC(t, setup, p1TestIdentity, 200+xAt, h)
		}
		carried := GenesisQC()
		if qc != nil {
			carried = *qc
		}
		extra, err := BuildHeaderExtra(ViewNumber(200+n), &carried)
		if err != nil {
			t.Fatal(err)
		}
		hashes, extras = append(hashes, h), append(extras, extra)
	}
	view := ViewNumber(220)
	probe, _ := newP1Engine(t, setup, 0)
	for probe.LeaderForView(view, setup.vs) == 0 || probe.LeaderForView(view+1, setup.vs) == 0 {
		view++
	}
	c1 := p1CommitQC(t, setup, p1TestIdentity, 201, hashes[1])
	lock := p1VoteQC(t, setup, p1TestIdentity, 200+lockAt, hashes[lockAt])
	p := &commitProducer{}
	st := &ConsensusState{View: view, LockedQC: c1, LastCommittedQC: c1, LastCommitVotedView: 201, LastCommitVotedHash: hashes[1], EntryQC: &lock}
	if isLock {
		st = &ConsensusState{View: view, LockedQC: lock, LastCommittedQC: c1}
	}
	s, e := restartedMember(t, setup, st, &p.lineageProducer)
	p.db, s.blockProducer = s.db, p
	arrive := func(n uint64) {
		var qc *QuorumCertificate
		if n > xAt {
			qc = &x
		}
		parent := types.Hash{}
		if n > 0 {
			parent = hashes[n-1]
		}
		v := ViewNumber(200 + n)
		if n == 0 {
			v = 0
		}
		if h := csHeader(t, s.db, n, parent, v, qc); h != hashes[n] {
			t.Fatalf("header %d", n)
		}
	}
	arrive(0)
	arrive(1)
	if err := s.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeadBlockHash(tx, hashes[1])
		return rawdb.WriteHotStuffCommittedHead(tx, hashes[1])
	}); err != nil {
		t.Fatal(err)
	}
	e.SetCommittedChain(NewDBCommittedChain(context.Background(), s.db))
	asked, fetched := 0, []types.Hash{}
	s.SetCommitQCSource(func(context.Context) []TipCommitQC { asked++; return nil }, nil, func(h types.Hash) { fetched = append(fetched, h) })
	s.takeStoredCommits()
	s.askForCommit()
	if asked != 1 || len(fetched) != 1 || fetched[0] != hashes[lockAt] || waitsForCommit(t, e) {
		t.Fatalf("asked %d, fetched %x, waits %v", asked, fetched, waitsForCommit(t, e))
	}
	out := make(chan EngineOutput, 256)
	e.mu.Lock()
	e.outputCh = out
	e.mu.Unlock()
	fork := csHeader(t, s.db, 2, hashes[1], view, &c1)
	if v := chVerdict(e, fork); v != headAllow {
		t.Fatalf("precondition: only the lock stands against the fork, the verdict is %v", v)
	}
	if isLock && memberVotes(t, setup, e, out, view, fork, hashes[1], c1) != 0 {
		t.Fatal("a fork got a vote")
	}
	for n := uint64(2); n <= lockAt+1; n++ {
		arrive(n)
		s.maybeCommitFromHeaderQC(extras[n])
	}
	if s.askForCommit(); asked != 1 {
		t.Fatal("the lock's block is here and the member still asks")
	}
	if v := chVerdict(e, fork); v != headRefuse || e.ch.src.known.hash != hashes[xAt] {
		t.Fatalf("the fork: %v, known commit %x, want refuse and X", v, e.ch.src.known.hash)
	}
	if memberVotes(t, setup, e, out, view+1, hashes[lockAt+1], hashes[lockAt], lock) != 1 {
		t.Fatal("no vote on the lock's block")
	}
}

// A header missing below the marker is fetched, also by a member that does not wait
// for a commit, and its peers are not asked for one.
func TestTheMissingHeaderBelowTheMarkerIsFetched(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, e := restartedMember(t, setup, &ConsensusState{View: 90, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}, &lineageProducer{})
	r := staleRows(t)
	missing := wcBlock(0xA0, 5)
	r.dropHeader(missing)
	e.SetCommittedChain(r.chain)
	asked, fetched := 0, []types.Hash{}
	s.SetCommitQCSource(func(context.Context) []TipCommitQC { asked++; return nil }, nil, func(h types.Hash) { fetched = append(fetched, h) })
	if s.askForCommit(); len(fetched) != 0 {
		t.Fatalf("fetched %x, nothing needs it yet", fetched)
	}
	e.mu.Lock()
	e.noteCommitted(&QuorumCertificate{View: 60, BlockHash: wcBlock(0xA0, 6)})
	e.noteCommitted(&QuorumCertificate{View: 40, BlockHash: wcBlock(0xA0, 4)})
	e.mu.Unlock()
	if s.askForCommit(); asked != 0 || len(fetched) != 1 || fetched[0] != missing {
		t.Fatalf("asked %d, fetched %x, want %x", asked, fetched, missing)
	}
	r.header(missing, 5, wcBlock(0xA0, 4))
	if s.askForCommit(); len(fetched) != 1 {
		t.Fatalf("fetched again: %x", fetched)
	}
}

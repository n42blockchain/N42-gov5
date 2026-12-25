// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

var csStartIdentity = H2V4ChainIdentity{ChainID: 1, GenesisHash: p1StartGenesis}

// csStart is a member that lost its committed-head marker and starts as a node
// does: Service.Start on a vote record and stored headers. Genesis, x (height 1,
// view 18), y (height 2 on x) and beside (height 2 on x, too) are stored.
type csStart struct {
	t               *testing.T
	setup           *testSetup
	db              kv.RwDB
	x, y, beside    types.Hash
	commit          QuorumCertificate // of view 18 for x
	s               *Service
	e               *ConsensusEngine
	asked           chan struct{}
	fetched         chan types.Hash
	answers         []TipCommitQC
	built           chan types.Hash
	recordedView    ViewNumber
	carriesNoCommit bool
	floor           ViewNumber
	record          func(*ConsensusState) // changes the record before the start, if set
	producer        BlockProducer         // of the service, if set
}

func newCSStart(t *testing.T, carriesNoCommit bool) *csStart {
	c := &csStart{t: t, setup: newTestSetup(t, 4), db: memdb.NewTestDB(t), asked: make(chan struct{}, 64), fetched: make(chan types.Hash, 64),
		built: make(chan types.Hash, 8), recordedView: 22}
	g := csHeader(t, c.db, 0, types.Hash{}, 0, nil)
	c.x = csHeader(t, c.db, 1, g, 18, nil)
	c.commit = p1CommitQC(t, c.setup, csStartIdentity, 18, c.x)
	carried := &c.commit
	if carriesNoCommit {
		c.floor = 2 // or genesis would be its last commit (genesis_commit.go)
		carried = nil
	}
	c.beside = csHeader(t, c.db, 2, c.x, 21, nil)
	c.y = csHeader(t, c.db, 2, c.x, 19, carried)
	if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeadBlockHash(tx, c.y)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return c
}

// start starts the member with lock and no commit in its record.
func (c *csStart) start(lock QuorumCertificate) {
	c.t.Helper()
	if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
		st := &ConsensusState{View: c.recordedView, LockedQC: lock, LastCommittedQC: GenesisQC(), HighestTimeoutView: 1, VoteFloor: c.floor}
		if c.record != nil {
			c.record(st)
		}
		return SaveConsensusState(tx, st)
	}); err != nil {
		c.t.Fatal(err)
	}
	h := p1StartHotStuff(c.t, c.setup, false)
	h.SetDataDir(c.t.TempDir())
	h.SetCommittedChain(NewDBCommittedChain(context.Background(), c.db))
	p0, _ := hsTMocknetPair(c.t)
	c.s, c.e = NewService(h, p0, c.db, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc"), h.Engine()
	if err := h.EnableH2V4(csStartIdentity); err != nil {
		c.t.Fatal(err)
	}
	c.s.SetH2V4Identity(csStartIdentity)
	if err := c.s.ConfigureVoteStore(filepath.Join(c.t.TempDir(), "votes"), p1StartGenesis, false); err != nil {
		c.t.Fatal(err)
	}
	if c.producer == nil {
		c.producer = &retryTestProducer{parents: c.built}
	}
	c.s.SetBlockProducer(c.producer)
	c.s.SetCommitQCSource(func(context.Context) []TipCommitQC { c.asked <- struct{}{}; return c.answers }, nil,
		func(h types.Hash) { c.fetched <- h })
	if err := c.s.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(c.s.Stop)
}

func (c *csStart) vote(view ViewNumber, h types.Hash) QuorumCertificate {
	return p1VoteQC(c.t, c.setup, csStartIdentity, view, h)
}

// The CommitQC in a stored header is a source at the start and goes into the lock.
func TestStartTakesTheStoredCommit(t *testing.T) {
	c := newCSStart(t, false)
	c.start(c.vote(17, types.Hash{0x17}))
	if waitsForCommit(t, c.e) || c.e.LockedQC().View != 18 || chVerdict(c.e, c.y) != headAllow {
		t.Fatalf("waits %v, lock %d", waitsForCommit(t, c.e), c.e.LockedQC().View)
	}
	time.Sleep(50 * time.Millisecond)
	if len(c.asked) != 0 {
		t.Fatal("a member with a source asks its peers")
	}
}

// The stored commit is compared with the lock at the start, although the member need
// not wait for one. With a lock of a later view on another chain only the block of the commit
// and those above it get a vote, and the member halts if the lock is a CommitQC too.
func TestStartComparesTheStoredCommitWithTheLock(t *testing.T) {
	for _, kind := range []string{"one chain", "two chains", "two commits"} {
		c := newCSStart(t, false)
		lock := c.vote(20, c.y)
		if kind != "one chain" {
			// The commit is on y, one view below a lock on the block beside it.
			c.commit = p1CommitQC(t, c.setup, csStartIdentity, 19, c.y)
			z := csHeader(t, c.db, 3, c.y, 20, &c.commit)
			if err := c.db.Update(context.Background(), func(tx kv.RwTx) error { rawdb.WriteHeadBlockHash(tx, z); return nil }); err != nil {
				t.Fatal(err)
			}
			if lock = c.vote(21, c.beside); kind == "two commits" {
				lock = p1CommitQC(t, c.setup, csStartIdentity, 21, c.beside)
			}
		}
		c.start(lock)
		if c.s.SafetyHalted() != (kind == "two commits") {
			t.Fatalf("%s: halted %v", kind, c.s.SafetyHalted())
		}
		if kind != "two chains" {
			continue
		}
		child := csHeader(t, c.db, 3, c.beside, 22, nil)
		for b, want := range map[types.Hash]bool{c.beside: false, child: false, c.y: true} {
			if v := chVerdict(c.e, b); (v == headAllow) != want {
				t.Fatalf("%s: %x %v, want a vote %v", kind, b[:4], v, want)
			}
		}
	}
}

// Without a stored commit the member asks its peers at the start.
func TestStartAsksForACommit(t *testing.T) {
	c := newCSStart(t, true)
	c.answers = []TipCommitQC{{QC: &c.commit, Number: 1}}
	c.start(c.vote(17, types.Hash{0x17}))
	for end := time.Now().Add(10 * time.Second); waitsForCommit(t, c.e); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("it still waits, asked %d times", len(c.asked))
		}
	}
}

// While the member waits it takes the CommitQC of an imported header, even one whose
// block is not here yet.
func TestStartedMemberTakesAnImportedHeadersCommit(t *testing.T) {
	c := newCSStart(t, true)
	c.start(c.vote(17, types.Hash{0x17}))
	if !waitsForCommit(t, c.e) {
		t.Fatal("precondition: it waits")
	}
	qc := p1CommitQC(t, c.setup, csStartIdentity, 20, types.Hash{0x20})
	extra, err := BuildHeaderExtra(21, &qc)
	if err != nil {
		t.Fatal(err)
	}
	if c.s.maybeCommitFromHeaderQC(extra); waitsForCommit(t, c.e) || c.e.LockedQC().View != 20 {
		t.Fatalf("waits %v, lock %d", waitsForCommit(t, c.e), c.e.LockedQC().View)
	}
}

// A stored commit above the recorded view enters the view after it. A leader of that
// view builds once: for the entry, not for the start too.
func TestStartByAStoredCommitBuildsOnce(t *testing.T) {
	c := newCSStart(t, false)
	c.recordedView = 10
	c.commit = p1CommitQC(t, c.setup, csStartIdentity, 19, c.y)
	z := csHeader(t, c.db, 3, c.y, 20, &c.commit)
	if err := c.db.Update(context.Background(), func(tx kv.RwTx) error { rawdb.WriteHeadBlockHash(tx, z); return nil }); err != nil {
		t.Fatal(err)
	}
	c.start(c.vote(9, types.Hash{0x09}))
	if c.e.CurrentView() != 20 || !c.e.IsCurrentLeader() {
		t.Fatalf("precondition: view %d, leader %v", c.e.CurrentView(), c.e.IsCurrentLeader())
	}
	select {
	case parent := <-c.built:
		if parent != c.y {
			t.Fatalf("built on %x", parent)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the leader of the view it entered built nothing")
	}
	select {
	case <-c.built:
		t.Fatal("built twice")
	case <-time.After(300 * time.Millisecond):
	}
}

// The CommitQC of an imported header raises the lock of a member that does not wait.
// One of the current view or above moves neither lock nor view.
func TestImportedHeadersCommitRaisesTheLock(t *testing.T) {
	c := newCSStart(t, false)
	z := csHeader(t, c.db, 3, c.y, 20, nil) // above the head
	c.start(c.vote(17, types.Hash{0x17}))
	for _, tc := range []struct{ commit, lock ViewNumber }{{20, 20}, {22, 20}, {30, 20}} {
		qc := p1CommitQC(t, c.setup, csStartIdentity, tc.commit, z)
		extra, err := BuildHeaderExtra(tc.commit+1, &qc)
		if err != nil {
			t.Fatal(err)
		}
		c.s.maybeCommitFromHeaderQC(extra)
		c.e.mu.Lock()
		known := c.e.ch.src.known.view
		c.e.mu.Unlock()
		if lock := c.e.LockedQC(); lock.View != tc.lock || known != tc.commit || c.e.CurrentView() != c.recordedView {
			t.Fatalf("commit %d: lock %d, want %d; known %d; view %d", tc.commit, lock.View, tc.lock, known, c.e.CurrentView())
		}
	}
}

// Of the commits in two stored headers, of the applied and of the canonical head, the
// higher one counts, whichever head carries it.
func TestStartTakesTheHighestStoredCommit(t *testing.T) {
	for _, appliedIsHigher := range []bool{true, false} {
		c := newCSStart(t, false) // y carries the commit of view 18
		high := p1CommitQC(t, c.setup, csStartIdentity, 19, c.y)
		z := csHeader(t, c.db, 3, c.y, 20, &high)
		if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
			if appliedIsHigher {
				return rawdb.WriteQMDBApplied(tx, 3, z)
			}
			rawdb.WriteHeadBlockHash(tx, z)
			return rawdb.WriteQMDBApplied(tx, 2, c.y)
		}); err != nil {
			t.Fatal(err)
		}
		c.start(c.vote(17, types.Hash{0x17}))
		c.e.mu.Lock()
		known := c.e.ch.src.known
		c.e.mu.Unlock()
		if known.view != 19 || known.hash != c.y || c.e.LockedQC().View != 19 {
			t.Fatalf("applied head higher %v: known commit %d, lock %d, want 19", appliedIsHigher, known.view, c.e.LockedQC().View)
		}
	}
}

// The marker is readable and the header of a stored commit above it is missing: its
// block is fetched, and no longer once it is here.
func TestStartFetchesTheBlockOfTheStoredCommit(t *testing.T) {
	c := newCSStart(t, false)
	high := p1CommitQC(t, c.setup, csStartIdentity, 19, c.y)
	z := csHeader(t, c.db, 3, c.y, 20, &high)
	if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeadBlockHash(tx, z)
		rawdb.DeleteHeaderNumber(tx, c.y)
		return rawdb.WriteHotStuffCommittedHead(tx, c.x)
	}); err != nil {
		t.Fatal(err)
	}
	c.start(c.commit) // the lock's block is x, which is here
	select {
	case h := <-c.fetched:
		if h != c.y {
			t.Fatalf("fetched %x, want the commit's block", h)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the commit's block is not fetched")
	}
	if v := chVerdict(c.e, c.beside); v != headWait {
		t.Fatalf("a block beside the commit: %v, want wait", v)
	}
	if h := csHeader(t, c.db, 2, c.x, 19, &c.commit); h != c.y {
		t.Fatal("precondition: the same block")
	}
	if _, need, _ := c.e.WaitsForCommit(); len(need) != 0 || chVerdict(c.e, c.beside) != headRefuse {
		t.Fatalf("still needs %x, beside: %v", need, chVerdict(c.e, c.beside))
	}
}

// The marker's own headers lead to the stored commit: it is below the marker and holds
// no vote, although its header is missing.
func TestStoredCommitBelowTheMarkerWithoutItsHeader(t *testing.T) {
	for _, far := range []bool{false, true} {
		c := newCSStart(t, false)
		marker, view := c.y, ViewNumber(19)
		if far {
			view = 20
			marker = csHeader(t, c.db, 3, c.y, view, &c.commit)
		}
		child := csHeader(t, c.db, uint64(view)-16, marker, 25, nil)
		if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
			rawdb.WriteHeadBlockHash(tx, marker)
			rawdb.DeleteHeaderNumber(tx, c.x)
			return rawdb.WriteHotStuffCommittedHead(tx, marker)
		}); err != nil {
			t.Fatal(err)
		}
		c.start(c.vote(17, types.Hash{0x17}))
		if v := chVerdict(c.e, child); v != headAllow {
			t.Fatalf("far %v: the block on the marker: %v, want allow", far, v)
		}
		beside := csHeader(t, c.db, uint64(view)-17, types.Hash{0x55}, 26, nil)
		if v := chVerdict(c.e, beside); v != headRefuse {
			t.Fatalf("far %v: a block beside the marker: %v, want refuse", far, v)
		}
		if _, need, _ := c.e.WaitsForCommit(); len(need) != 0 {
			t.Fatalf("far %v: still needs %x", far, need)
		}
	}
}

// unappliedProducer refuses a block that is not executed, as the block chain does.
type unappliedProducer struct{ *retryTestProducer }

func (unappliedProducer) CommitToCanonical(types.Hash) error { return errors.New("not executed") }

// A stored commit is a commit like any other for a member that abstains: it ends the
// abstention only above a floor that counts, and with its block executed. The CommitQC
// in the header of an imported block does no more.
func TestStoredCommitAtAnAbstainingMember(t *testing.T) {
	for _, tc := range []struct {
		name            string
		floor           ViewNumber // 0: a record without a signature
		barred, applied bool
		ends            bool
	}{
		{"above the floor, executed", 17, false, true, true},
		{"above the floor, not executed", 17, false, false, false},
		{"at the floor", 19, false, true, false},
		{"below the floor", 30, false, true, false},
		{"the floor is barred", 17, true, true, false},
		{"no signature and no floor", 0, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCSStart(t, false)
			c.recordedView = 10
			c.commit = p1CommitQC(t, c.setup, csStartIdentity, 19, c.y)
			z := csHeader(t, c.db, 3, c.y, 20, &c.commit)
			if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
				rawdb.WriteHeadBlockHash(tx, z)
				if tc.applied {
					return rawdb.WriteQMDBApplied(tx, 3, z)
				}
				return rawdb.WriteQMDBApplied(tx, 1, c.x)
			}); err != nil {
				t.Fatal(err)
			}
			if !tc.applied {
				c.producer = unappliedProducer{&retryTestProducer{parents: c.built}}
			}
			c.record = func(st *ConsensusState) {
				st.HighestTimeoutView = 0
				if tc.floor > 0 {
					st.VoteFloorPending, st.LeastVoteFloor = true, tc.floor
					st.VoteFloorGiven, st.VoteFloorBarred = !tc.barred, tc.barred
				}
			}
			c.start(c.vote(9, types.Hash{0x09}))
			if lock := c.e.LockedQC().View; lock != 19 {
				t.Fatalf("lock of view %d, want the stored commit", lock)
			}
			extra, err := BuildHeaderExtra(20, &c.commit)
			if err != nil {
				t.Fatal(err)
			}
			// Below the commit, or the header has nothing to advance.
			if err := c.db.Update(context.Background(), func(tx kv.RwTx) error { rawdb.WriteHeadBlockHash(tx, c.x); return nil }); err != nil {
				t.Fatal(err)
			}
			c.s.maybeCommitFromHeaderQC(extra)
			p1Event(t, c.e, EventBlockImported, types.Hash{0x35}, types.Hash{})
			wait := 300 * time.Millisecond
			if tc.ends {
				wait = 20 * time.Second
			}
			pending := true
			for end := time.Now().Add(wait); pending && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
				_, pending = c.e.VoteFloor()
			}
			if pending == tc.ends {
				t.Fatalf("abstains %v, want %v", pending, !tc.ends)
			}
			if _, err := c.e.signLockedForTest(); pending && err == nil {
				t.Fatal("signs while it abstains")
			}
		})
	}
}

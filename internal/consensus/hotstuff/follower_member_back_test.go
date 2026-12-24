// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"maps"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// markerChain is a chain whose commits set the canonical rows, the head and the
// committed-head marker of its database, as those of the node do.
type markerChain struct {
	t  *testing.T
	db kv.RwDB
}

func (c *markerChain) DB() kv.RwDB { return c.db }

func (c *markerChain) CommitToCanonical(hash types.Hash) error {
	return c.CommitToCanonicalWith(hash, nil)
}

func (c *markerChain) CommitToCanonicalWith(hash types.Hash, inTx func(kv.RwTx) error) error {
	return c.db.Update(context.Background(), func(tx kv.RwTx) error {
		for cur := hash; ; {
			n := rawdb.ReadHeaderNumber(tx, cur)
			if n == nil {
				c.t.Fatalf("commit of the unknown block %x", cur[:4])
			}
			if have, err := rawdb.ReadCanonicalHash(tx, *n); err != nil || have == cur {
				if err != nil {
					return err
				}
				break
			}
			if err := rawdb.WriteCanonicalHash(tx, cur, *n); err != nil {
				return err
			}
			cur = rawdb.ReadHeader(tx, cur, *n).ParentHash
		}
		rawdb.WriteHeadBlockHash(tx, hash)
		if err := rawdb.WriteHotStuffCommittedHead(tx, hash); err != nil || inTx == nil {
			return err
		}
		return inTx(tx)
	})
}

// memberDir is the data directory of member 0: its chain database and, if votes
// is set, its separate vote store.
type memberDir struct {
	t      *testing.T
	setup  *testSetup
	db     kv.RwDB
	votes  string
	chain  *markerChain
	blocks []types.Hash // block n is of view n
	// carried is the CommitQC in the headers stored from here on, if set.
	carried *QuorumCertificate
}

func newMemberDir(t *testing.T, separate bool) *memberDir {
	t.Helper()
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	d := &memberDir{t: t, setup: newTestSetup(t, 4), db: memdb.NewTestDB(t)}
	d.chain = &markerChain{t: t, db: d.db}
	if separate {
		d.votes = filepath.Join(t.TempDir(), "votes")
	}
	d.blocks = []types.Hash{d.store(0, types.Hash{}, 0)}
	if err := d.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeadBlockHash(tx, d.blocks[0])
		return rawdb.WriteCanonicalHash(tx, d.blocks[0], 0)
	}); err != nil {
		t.Fatal(err)
	}
	return d
}

// store writes the header of a block and returns its hash. Blocks of one height
// differ by their view.
func (d *memberDir) store(n uint64, parent types.Hash, view ViewNumber) types.Hash {
	d.t.Helper()
	extra, err := buildHeaderExtra(view, d.carried)
	if err != nil {
		d.t.Fatal(err)
	}
	// Block 0 stands for the genesis of p1TestIdentity, which has no header.
	// Therefore the tests begin above a committed block 1.
	h := &block.Header{ParentHash: parent, Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0), Extra: extra}
	if err := d.db.Update(context.Background(), func(tx kv.RwTx) error { rawdb.WriteHeader(tx, h); return nil }); err != nil {
		d.t.Fatal(err)
	}
	return h.Hash()
}

// next is the next block of the chain.
func (d *memberDir) next() types.Hash {
	n := len(d.blocks)
	d.blocks = append(d.blocks, d.store(uint64(n), d.blocks[n-1], ViewNumber(n)))
	return d.blocks[n]
}

type memberRun struct {
	*memberDir
	s  *Service
	e  *ConsensusEngine
	ch chan EngineOutput
}

// start runs the member on its directory; rule false leaves out the vote rule
// on the committed head.
func (d *memberDir) start(floor *uint64, rule bool) *memberRun {
	d.t.Helper()
	e, ch := newP1Engine(d.t, d.setup, 0)
	e.SetSelfAddress(d.setup.validators[0].Address)
	if rule {
		e.SetCommittedChain(NewDBCommittedChain(context.Background(), d.db))
	}
	// The chain ID is part of the vote store's identity.
	cfg := &params.ChainConfig{ChainID: new(big.Int).SetUint64(p1TestIdentity.ChainID), N42Profile: params.N42Profile1}
	s := NewService(&HotStuff{engine: e, chainConfig: cfg}, nil, d.db, "test", "test")
	d.t.Cleanup(func() { s.cancel(); s.closeVoteStore() })
	if d.votes != "" {
		if err := s.ConfigureVoteStore(d.votes, types.Hash{42}, true); err != nil {
			d.t.Fatal(err)
		}
	}
	if floor != nil {
		if err := s.SetOperatorVoteFloor(*floor); err != nil {
			d.t.Fatal(err)
		}
	}
	for _, step := range []func() error{s.openVoteStore, s.recoverState, s.seedVoteStore} {
		if err := step(); err != nil {
			d.t.Fatalf("the member does not start: %v", err)
		}
	}
	e.SetVoteJournal(s)
	return &memberRun{memberDir: d, s: s, e: e, ch: ch}
}

func (r *memberRun) stop() { r.s.cancel(); r.s.closeVoteStore() }

// propose gives the member a proposal of view for block on parent and the
// block. It returns the votes it signs.
func (r *memberRun) propose(view ViewNumber, hash, parent types.Hash, justify QuorumCertificate) int {
	r.t.Helper()
	drainOutputs(r.ch)
	leader := int(LeaderForView(view, r.setup.vs))
	_ = p1Deliver(r.e, MsgProposal, p1Proposal(r.setup, p1TestIdentity, view, hash, justify, leader)) // may be refused
	r.e.noteProfile1HeaderView(hash, view)
	p1Executed(r.t, r.e, hash, parent)
	p1Event(r.t, r.e, EventBlockChecked, hash, parent)
	return p1Votes(r.ch, MsgVote)
}

// offer is propose followed by the PrepareQC of the block. It returns the votes
// of the two rounds.
func (r *memberRun) offer(view ViewNumber, hash, parent types.Hash, justify QuorumCertificate) int {
	r.t.Helper()
	votes := r.propose(view, hash, parent, justify)
	_ = p1Deliver(r.e, MsgPrepareQC, &PrepareQCMsg{View: view, BlockHash: hash, QC: p1VoteQC(r.t, r.setup, p1TestIdentity, view, hash)})
	return votes + p1Votes(r.ch, MsgCommitVote)
}

// decided gives the member the CommitQC of block n and commits it.
func (r *memberRun) decided(n int) {
	r.t.Helper()
	commitTo(r.t, r.setup, r.e, ViewNumber(n), r.blocks[n], r.blocks[n-1])
	if err := r.chain.CommitToCanonical(r.blocks[n]); err != nil {
		r.t.Fatal(err)
	}
}

func (r *memberRun) prepared(n int) QuorumCertificate {
	return p1VoteQC(r.t, r.setup, p1TestIdentity, ViewNumber(n), r.blocks[n])
}

// records returns every consensus record of the directory but the follower's
// own one, by store and key.
func (d *memberDir) records() map[string][]byte {
	d.t.Helper()
	all := map[string][]byte{}
	read := func(store string, db kv.RoDB) {
		if err := db.View(context.Background(), func(tx kv.Tx) error {
			return tx.ForEach(modules.HotStuffState, nil, func(k, v []byte) error {
				if !bytes.Equal(k, followerCommitQCKey) {
					all[store+string(k)] = bytes.Clone(v)
				}
				return nil
			})
		}); err != nil {
			d.t.Fatal(err)
		}
	}
	read("chain/", d.db)
	if d.votes != "" {
		db := openCrashMain(d.t, d.votes)
		defer db.Close()
		read("votes/", db)
	}
	return all
}

// follow runs the directory without a consensus engine while blocks more are
// committed, and checks that the member's records stay as they are.
func (d *memberDir) follow(blocks int) {
	d.t.Helper()
	before := d.records()
	want := 1
	if d.votes != "" {
		want = 2
	}
	if n := len(before); n < want {
		d.t.Fatalf("%d records before the run", n)
	}
	f, err := NewDecideFollower(newFollowerTestEngine(d.t, d.setup), d.chain, noopFollowerP2P{}, p1TestIdentity)
	if err != nil {
		d.t.Fatal(err)
	}
	_ = f.Start() // ends at the subscription: no network here
	for range blocks {
		h := d.next()
		qc := p1CommitQC(d.t, d.setup, p1TestIdentity, ViewNumber(len(d.blocks)-1), h)
		if err := f.HandleMessage(decideGossip(d.t, p1TestIdentity, &qc)); err != nil {
			d.t.Fatal(err)
		}
	}
	f.Stop()
	_, head, present, err := NewDBCommittedChain(context.Background(), d.db).CommittedHead()
	if err != nil || !present || head != d.blocks[len(d.blocks)-1] {
		d.t.Fatalf("the follower committed up to %x, %v", head[:4], err)
	}
	if after := d.records(); !maps.EqualFunc(before, after, bytes.Equal) {
		d.t.Fatalf("the records changed: %d before, %d after", len(before), len(after))
	}
}

func inBothStores(t *testing.T, f func(t *testing.T, separate bool)) {
	t.Run("one store", func(t *testing.T) { f(t, false) })
	t.Run("separate vote store", func(t *testing.T) { f(t, true) })
}

// The data directory of a member serves a run without a consensus engine and
// then the member again. That run leaves the member's records alone. The member
// votes in no view it voted in before, for no block beside the higher committed
// head, and with the others again above it.
func TestMemberAfterARunAsFollower(t *testing.T) {
	const signed, more = 7, 400
	inBothStores(t, func(t *testing.T, separate bool) {
		d, zero := newMemberDir(t, separate), uint64(0)
		r := d.start(&zero, true)
		d.next()
		r.decided(1)
		for n := 2; n < signed; n++ {
			if h := d.next(); LeaderForView(ViewNumber(n), d.setup.vs) != 0 {
				if votes := r.offer(ViewNumber(n), h, d.blocks[n-1], r.prepared(n-1)); votes != 2 {
					t.Fatalf("view %d: %d votes, want 2", n, votes)
				}
			}
			r.decided(n)
		}
		// In the last view it votes in the first round only, so its lock allows
		// another block there.
		if votes := r.propose(signed, d.next(), d.blocks[signed-1], r.prepared(signed-1)); votes != 1 {
			t.Fatalf("%d votes in view %d", votes, signed)
		}
		r.stop()

		d.follow(more)
		top := signed + more

		// Another block gets no vote of a round in which the member voted in that
		// view, also without the rule on the committed head.
		for _, rule := range []bool{true, false} {
			r = d.start(nil, rule)
			if v := r.e.CurrentView(); v < signed {
				t.Fatalf("starts in view %d", v)
			}
			for n := signed - 1; n <= signed; n++ {
				ask := r.offer
				if n == signed {
					ask = r.propose
				}
				other := d.store(uint64(n), d.blocks[n-1], ViewNumber(1000+n))
				if votes := ask(ViewNumber(n), other, d.blocks[n-1], r.prepared(n-1)); votes != 0 {
					t.Fatalf("rule %v: %d votes for another block in view %d", rule, votes, n)
				}
			}
			r.stop()
		}

		// A later view: a block on the lock of the member that is beside the
		// committed head. Only the rule on that head refuses it.
		for _, rule := range []bool{true, false} {
			r = d.start(nil, rule)
			tc := p1TC(t, d.setup, ViewNumber(top+1), r.prepared(signed))
			if err := r.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, CertView: tc.View, TC: &tc}); err != nil {
				t.Fatal(err)
			}
			view := r.e.CurrentView()
			if view <= ViewNumber(top) || LeaderForView(view, d.setup.vs) == 0 {
				t.Fatalf("view %d", view)
			}
			beside := d.store(signed+1, d.blocks[signed], 2000)
			p1Event(t, r.e, EventBlockImported, d.blocks[signed], d.blocks[signed-1])
			if voted := r.propose(view, beside, d.blocks[signed], tc.HighQC) != 0; voted == rule {
				t.Fatalf("rule %v: voted %v", rule, voted)
			}
			r.stop()
		}
	})
}

// After that run the member takes part again: it votes in both rounds for the
// blocks above the committed head.
func TestMemberVotesAfterARunAsFollower(t *testing.T) {
	inBothStores(t, func(t *testing.T, separate bool) {
		d, zero := newMemberDir(t, separate), uint64(0)
		r := d.start(&zero, true)
		d.next()
		r.decided(1)
		if votes := r.offer(2, d.next(), d.blocks[1], r.prepared(1)); votes != 2 {
			t.Fatalf("%d votes in view 2", votes)
		}
		r.stop()
		d.follow(400)
		r = d.start(nil, true)
		top := len(d.blocks) - 1
		r.decided(top)
		for n := top + 1; n <= top+8; n++ {
			if h := d.next(); LeaderForView(ViewNumber(n), d.setup.vs) != 0 {
				if votes := r.offer(ViewNumber(n), h, d.blocks[n-1], r.prepared(n-1)); votes != 2 {
					t.Fatalf("view %d: %d votes, want 2", n, votes)
				}
			}
			r.decided(n)
		}
	})
}

// A member without a vote record abstains. Commits made by a run without a
// consensus engine do not end that, also when they are above a floor collected
// later. A CommitQC above the floor that the engine itself holds does.
func TestAbstentionOutlastsARunAsFollower(t *testing.T) {
	inBothStores(t, func(t *testing.T, separate bool) {
		d := newMemberDir(t, separate)
		abstains := func(r *memberRun, when string, want bool) {
			t.Helper()
			if _, pending := r.e.VoteFloor(); pending != want {
				t.Fatalf("%s: abstains %v, want %v", when, pending, want)
			}
		}
		r := d.start(nil, true)
		abstains(r, "first start", true)
		r.stop()
		d.follow(400)
		top := len(d.blocks) - 1

		r = d.start(nil, true)
		abstains(r, "after the run", true)
		if _, _, err := r.e.SetViewReportFloor(300, 0); err != nil {
			t.Fatal(err)
		}
		p1Executed(t, r.e, d.blocks[top], d.blocks[top-1])
		r.e.NoteCommittedOnOwnChain(d.blocks[top])
		if err := timeoutNow(r.e); err != nil {
			t.Fatal(err)
		}
		abstains(r, "with a floor below the committed head", true)
		if _, err := r.e.signLockedForTest(); err == nil {
			t.Fatal("signs while it abstains")
		}
		r.decided(top)
		abstains(r, "with a CommitQC above the floor", false)
		// It gave up the view it was in; it votes in a later one.
		voted := false
		for n := top + 1; n <= top+4; n++ {
			if h := d.next(); LeaderForView(ViewNumber(n), d.setup.vs) != 0 {
				voted = r.offer(ViewNumber(n), h, d.blocks[n-1], r.prepared(n-1)) == 2
			}
			r.decided(n)
		}
		if !voted {
			t.Fatal("no vote after the end")
		}
	})
}

// The same through Service.Start: the marker that the run moved and the CommitQC in
// the header of the head are both here. The member starts with its lock on that commit,
// asks nobody, and votes above the committed head only.
func TestServiceStartAfterARunAsFollower(t *testing.T) {
	inBothStores(t, func(t *testing.T, separate bool) {
		d, zero := newMemberDir(t, separate), uint64(0)
		r := d.start(&zero, true)
		d.next()
		r.decided(1)
		if votes := r.offer(2, d.next(), d.blocks[1], r.prepared(1)); votes != 2 {
			t.Fatalf("%d votes in view 2", votes)
		}
		r.stop()
		d.follow(40)
		top := len(d.blocks) - 1
		commit := p1CommitQC(t, d.setup, p1TestIdentity, ViewNumber(top), d.blocks[top])
		d.carried = &commit
		d.follow(1) // its header carries the commit of top
		head := d.blocks[top+1]

		h := p1StartHotStuff(t, d.setup, false)
		h.chainConfig.ChainID = new(big.Int).SetUint64(p1TestIdentity.ChainID)
		h.SetDataDir(t.TempDir())
		h.SetCommittedChain(NewDBCommittedChain(context.Background(), d.db))
		p0, _ := hsTMocknetPair(t)
		s, e := NewService(h, p0, d.db, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc"), h.Engine()
		if err := h.EnableH2V4(p1TestIdentity); err != nil {
			t.Fatal(err)
		}
		s.SetH2V4Identity(p1TestIdentity)
		votes := d.votes
		if !separate {
			votes = filepath.Join(t.TempDir(), "votes")
		}
		if err := s.ConfigureVoteStore(votes, types.Hash{42}, separate); err != nil {
			t.Fatal(err)
		}
		s.SetBlockProducer(&retryTestProducer{parents: make(chan types.Hash, 8)})
		asked := make(chan struct{}, 64)
		s.SetCommitQCSource(func(context.Context) []TipCommitQC { asked <- struct{}{}; return nil }, nil, nil)
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Stop)

		if _, silent := e.VoteFloor(); silent || s.SafetyHalted() || waitsForCommit(t, e) || len(asked) != 0 {
			t.Fatalf("abstains %v, halted %v, waits %v, asked %d", silent, s.SafetyHalted(), waitsForCommit(t, e), len(asked))
		}
		if lock := e.LockedQC(); lock.View != commit.View || lock.BlockHash != commit.BlockHash {
			t.Fatalf("the lock is of view %d, want the stored commit of view %d", lock.View, commit.View)
		}
		out := make(chan EngineOutput, 256)
		e.mu.Lock()
		e.outputCh = out
		e.mu.Unlock()
		views := followerViews(t, d.setup, ViewNumber(top+10), 2)
		beside := d.store(uint64(top+1), d.blocks[top], views[0])
		if memberVotes(t, d.setup, e, out, views[0], beside, d.blocks[top], commit) != 0 {
			t.Fatal("a vote beside the committed head")
		}
		child := d.store(uint64(top+2), head, views[1])
		justify := p1VoteQC(t, d.setup, p1TestIdentity, ViewNumber(top+1), head)
		if n := memberVotes(t, d.setup, e, out, views[1], child, head, justify); n != 1 {
			t.Fatalf("%d votes on the committed head", n)
		}
	})
}

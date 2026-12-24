// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	logv3 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The leader forms the CommitQC of its view. On the chain of the commit known here it
// commits and sends the Decide. On another chain the halt comes first: no Decide leaves,
// nothing is committed, and lock and last commit stay.
func TestOwnCommitQCOfAnotherChain(t *testing.T) {
	for _, other := range []bool{false, true} {
		a, h := ledView(t, 21)
		c := csChain()
		parent := aaHash(20)
		if other {
			parent = types.Hash{0xB2}
		}
		c.add(h, parent)
		c.commit(aaHash(18))
		a.e.SetCommittedChain(c)
		halts := 0
		a.e.setForkHalt(func(string) { halts++ })
		known := a.commitQC(19)
		if err := a.e.TakeCommitQC(&known, "test"); err != nil {
			t.Fatal(err)
		}
		a.outs()
		before := a.state()
		for _, i := range a.others()[:2] {
			a.commitVote(21, h, i)
		}
		outs, s := a.outs(), a.state()
		if !other {
			if committedOnce(t, outs, h); s.Committed != 21 || halts != 0 {
				t.Fatalf("state %+v, %d halts", s, halts)
			}
			continue
		}
		for _, o := range outs {
			if o.Type == OutputBlockCommitted || o.Message != nil && o.Message.Type == MsgDecide {
				t.Fatalf("output %+v", o)
			}
		}
		if s.Committed != 19 || s.Lock != before.Lock || halts != 1 {
			t.Fatalf("state %+v, before %+v, %d halts", s, before, halts)
		}
	}
}

// A commit vote has the lock in memory on disk before it leaves, also while the record
// leaves that lock out because an earlier commit without a header is not met below it.
func TestCommitVoteWritesALockThatWaits(t *testing.T) {
	const v ViewNumber = 21
	a := aaNew(t, 0, v, 1)
	c := csChain()
	c.add(aaHash(v), aaHash(20))
	c.commit(aaHash(18))
	a.e.SetCommittedChain(c)
	missing := p1CommitQC(t, a.setup, p1TestIdentity, 19, types.Hash{0xC9})
	if err := a.e.TakeCommitQC(&missing, "test"); err != nil {
		t.Fatal(err)
	}
	_ = p1Deliver(a.e, MsgProposal, p1Proposal(a.setup, p1TestIdentity, v, aaHash(v), a.prepareQC(20), a.leader(v)))
	a.e.noteProfile1HeaderView(aaHash(v), v)
	p1Event(t, a.e, EventBlockChecked, aaHash(v), aaHash(20))
	p1Event(t, a.e, EventBlockImported, aaHash(20), aaHash(19))
	p1Executed(t, a.e, aaHash(v), aaHash(20))
	a.outs()
	a.j.records = nil
	a.report(a.prepareQC(v))
	votes := 0
	for _, o := range a.outs() {
		if o.Message != nil && o.Message.Type == MsgCommitVote {
			votes++
		}
	}
	if votes != 1 {
		t.Fatalf("%d commit votes, want 1", votes)
	}
	written := false
	for _, r := range a.j.records {
		written = written || r.LastCommitVotedView == v && r.LockedQC.View == v
	}
	a.e.mu.Lock()
	waits := a.e.earlierCommitNotMet(aaHash(v), v)
	a.e.mu.Unlock()
	if !written || !waits {
		t.Fatalf("lock written with the vote: %v, the lock waits: %v", written, waits)
	}
}

// The chain refuses two commits of the other chain one after the other. Neither is taken
// up again, nor any other that is not shown to stand on the marker; one that does is.
func TestTwoRefusedCommits(t *testing.T) {
	a := aaNew(t, 0, 25, 1)
	c := csChain()
	c.commit(aaHash(18))
	a.e.SetCommittedChain(c)
	first, second := types.Hash{0xD1}, types.Hash{0xD2} // no header here
	a.e.refuseCommit(first)
	a.e.refuseCommit(second)
	for i, h := range []types.Hash{first, second, {0xD3}, first} {
		qc := p1CommitQC(t, a.setup, p1TestIdentity, ViewNumber(21+i), h)
		if err := a.e.TakeCommitQC(&qc, "test"); err != nil {
			t.Fatal(err)
		}
		if s := a.state(); s.Committed != 0 || s.Lock != 0 {
			t.Fatalf("commit %x: state %+v", h[:1], s)
		}
	}
	own := a.commitQC(20)
	if err := a.e.TakeCommitQC(&own, "test"); err != nil {
		t.Fatal(err)
	}
	if s := a.state(); s.Committed != 20 {
		t.Fatalf("own commit: state %+v", s)
	}
}

// The cost with the engine mutex held: a member far behind with many waiting commits, and
// the usual commit on the marker.
func BenchmarkEarlierCommitNotMet(b *testing.B) {
	for _, bc := range []struct {
		name            string
		behind, waiting int
		again           bool
	}{
		{"usual", 1, 0, false},
		{"one waits", 2, 1, false},
		{"behind 1000, 64 wait, first", 1000, 64, false},
		{"behind 1000, 64 wait, again", 1000, 64, true},
		{"behind 1000, 1000 wait, first", 1000, 1000, false},
		{"behind 1000, 1000 wait, again", 1000, 1000, true},
	} {
		b.Run(bc.name, func(b *testing.B) {
			t := &testing.T{}
			db := memdb.NewTestDB(b)
			parent, view := types.Hash{0x01}, ViewNumber(100)
			var chain []types.Hash
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				for i := range bc.behind + 1 {
					h := ffHeader(t, uint64(i+1), parent, view+ViewNumber(i), nil)
					rawdb.WriteHeader(tx, h)
					parent = h.Hash()
					chain = append(chain, parent)
				}
				return rawdb.WriteHotStuffCommittedHead(tx, chain[0])
			}); err != nil {
				b.Fatal(err)
			}
			e, _ := newP1Engine(t, newTestSetup(t, 4), 0)
			e.SetCommittedChain(NewDBCommittedChain(context.Background(), db))
			e.mu.Lock()
			defer e.mu.Unlock()
			top := view + ViewNumber(bc.behind)
			for i := range bc.waiting {
				h := chain[len(chain)-2-i%max(bc.behind-1, 1)]
				if i%2 == 1 {
					h = types.Hash{0xEE, byte(i >> 8), byte(i)} // its header is missing
				}
				e.ch.waiting.add(waitingCommit{hash: h, view: top - 1})
			}
			e.ch.aboveMarker, e.ch.aboveView = chain[len(chain)-1], top
			b.ResetTimer()
			for range b.N {
				if !bc.again {
					e.ch.met = nil
				}
				e.earlierCommitNotMet(chain[len(chain)-1], top)
			}
		})
	}
}

// The certificate of the other chain was adopted while its header was missing, and is in
// the record of chaindata and in that of the separate vote store. The halt puts both right.
// So does a start after a stop that left it in both or in one of them, with the halt file
// and without it: the member is halted, and no record names the other chain. The newer vote
// of the two stores and the higher lock stay.
func TestBothRecordsAreCleaned(t *testing.T) {
	defer func(d time.Duration) { commitAskInterval = d }(commitAskInterval)
	commitAskInterval = 100 * time.Millisecond
	for _, crash := range []string{"both left", "vote store left", "chaindata left"} {
		for _, file := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/file %v", crash, file), func(t *testing.T) {
				m := newFFMember(t, true, 26)
				k := m.k.Hash()
				votes := func(f func(tx kv.RwTx) error) {
					t.Helper()
					db, err := mdbx.NewMDBX(logv3.New()).Path(m.votes).MapSize(64 * datasize.MB).GrowthStep(4 * datasize.MB).
						WithTableCfg(func(kv.TableCfg) kv.TableCfg { return kv.TableCfg{modules.HotStuffState: kv.TableCfgItem{}} }).Open(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					if err := db.Update(context.Background(), f); err != nil {
						t.Fatal(err)
					}
				}
				// records returns both records of the stopped member.
				records := func() (r [2]*ConsensusState) {
					t.Helper()
					load := func(i int) func(tx kv.RwTx) error {
						return func(tx kv.RwTx) (err error) { r[i], err = LoadConsensusState(tx); return err }
					}
					m.update(load(0))
					votes(load(1))
					return r
				}
				names := func(st *ConsensusState) bool {
					return st.UndecidedCommit != nil && st.UndecidedCommit.BlockHash == k || st.EntryQC != nil && st.EntryQC.BlockHash == k ||
						st.LastCommittedQC.BlockHash == k
				}

				m.record(26, m.commits[4])
				m.start()
				m.decide(26, k, m.kQC)
				m.wait("the header is asked for", func() bool { return m.asked(k) })
				m.stop(false)
				m.start() // writes the merged record into the vote store
				m.stop(false)
				for i, st := range records() {
					if !names(st) {
						t.Fatalf("record %d does not have the certificate", i)
					}
				}
				m.start()
				m.wait("the header is asked for again", func() bool { return m.asked(k) })
				m.s.NotifyCommittedHeader(m.k)
				if !m.s.SafetyHalted() {
					t.Fatal("not halted")
				}
				m.stop(false)
				for i, st := range records() {
					if names(st) {
						t.Fatalf("record %d still has the certificate", i)
					}
				}

				if text := m.haltFile(); !strings.Contains(text, "block of the other chain: "+k.Hex()+"\n") ||
					!strings.Contains(text, "block "+k.Hex()+" parent "+m.k.ParentHash.Hex()+"\n") || !strings.Contains(text, "carried out here, committed head: ") {
					t.Fatalf("the file names neither the block nor its link: %s", text)
				}

				// What a stop before the records were put right leaves, with a vote in each
				// store that the other one does not have.
				put := func(tx kv.RwTx, left bool, vote, commitVote ViewNumber) error {
					st, err := LoadConsensusState(tx)
					if err != nil {
						return err
					}
					if left {
						st.UndecidedCommit, st.EntryQC = &m.kQC, &m.kQC
					}
					st.LastVotedView, st.LastVotedHash = vote, types.Hash{byte(vote)}
					st.LastCommitVotedView, st.LastCommitVotedHash = commitVote, m.chain[4].Hash()
					st.LockedQC = p1VoteQC(t, m.setup, csStartIdentity, commitVote, m.chain[4].Hash()) // it rests on
					return writeConsensusState(tx, st)
				}
				m.update(func(tx kv.RwTx) error {
					if !file { // with the file its links are enough
						rawdb.WriteHeader(tx, m.k)
					}
					return put(tx, crash != "vote store left", 40, 31)
				})
				votes(func(tx kv.RwTx) error { return put(tx, crash != "chaindata left", 30, 41) })
				if !file {
					if err := os.Remove(SafetyHaltFilePath(m.haltDir)); err != nil {
						t.Fatal(err)
					}
				}
				for range 2 {
					m.start()
					if last := m.e.LastCommittedQC(); !m.s.SafetyHalted() || m.haltFile() == "" || last.BlockHash == k {
						t.Fatalf("halted %v, file %q, last commit %d", m.s.SafetyHalted(), m.haltFile(), last.View)
					}
					m.stop(false)
					for i, st := range records() {
						if names(st) {
							t.Fatalf("record %d has the certificate after a start", i)
						}
						if st.LastVotedView != 40 || st.LastCommitVotedView != 41 || st.LockedQC.View != 41 {
							t.Fatalf("record %d: votes %d and %d, lock %d", i, st.LastVotedView, st.LastCommitVotedView, st.LockedQC.View)
						}
					}
				}
				// The records are clean: without the file the member takes part again.
				if err := os.Remove(SafetyHaltFilePath(m.haltDir)); err != nil {
					t.Fatal(err)
				}
				m.start()
				defer m.stop(false)
				if m.s.SafetyHalted() {
					t.Fatal("halted on clean records")
				}
			})
		}
	}
}

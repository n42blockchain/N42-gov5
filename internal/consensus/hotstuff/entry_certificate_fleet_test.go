// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

// ruledFleet is a feFleet whose members run the committed-head rule, each over a chain of
// its own that outlives a restart.
type ruledFleet struct {
	*feFleet
	chains []*fakeCommittedChain
}

func newRuledFleet(t *testing.T, n int) *ruledFleet {
	f := &ruledFleet{feFleet: newFEFleet(t, n)}
	for range n {
		f.chains = append(f.chains, newFakeCommittedChain(p1TestIdentity.GenesisHash))
	}
	f.onRoute = func(from int, o EngineOutput) {
		f.observe(from, o)
		if o.Type == OutputBlockCommitted {
			f.store(from, o.Hash)
			f.chains[from].commit(o.Hash)
		}
	}
	return f
}

// store writes the headers from h down to the first one that is stored.
func (f *ruledFleet) store(i int, h types.Hash) {
	if _, _, ok := f.chains[i].HeaderInfo(h); ok {
		return
	}
	f.store(i, f.parent[h])
	f.chains[i].add(h, f.parent[h])
}

// startRuled starts member i in the order of Service.Start and reports whether it halted.
func (f *ruledFleet) startRuled(i int, floor *uint64) (halted bool) {
	f.t.Helper()
	e, out, s := feMember(f.t, f.setup, i, f.dbs[i], floor, FloorEntryOff)
	e.SetCommittedChain(f.chains[i])
	e.setForkHalt(s.haltOnFoundFork(s.engine.DataDir()))
	if err := s.cleanRecordsAtStart(nil); err != nil {
		f.t.Fatal(err)
	}
	if err := s.recoverState(); err != nil {
		f.t.Fatalf("node %d: %v", i, err)
	}
	e.SetVoteJournal(s)
	f.engines[i], f.chans[i], f.svcs[i] = e, out, s
	return s.safetyHalted.Load()
}

// A view ends with a certificate of the first round that not every member sees, and the
// next leader's block is committed beside its block. Members that entered a view by that
// certificate have it in the record. More than f of them, up to all, start again with it at
// the same time: none halts, and the fleet commits further blocks.
func TestFleetStartsWithEntryCertificatesBesideTheCommit(t *testing.T) {
	const n, quorum, f1 = 7, 5, 3
	for _, holders := range []int{f1, quorum, n} {
		f := newRuledFleet(t, n)
		for i := range n {
			if f.startRuled(i, new(uint64)) {
				t.Fatalf("node %d halted at genesis", i)
			}
		}
		commits := func(want int) bool {
			for range 400 {
				least := len(f.commits[0])
				for _, c := range f.commits {
					least = min(least, len(c))
				}
				if least >= want {
					return true
				}
				f.stepLive(feAll(n))
			}
			return false
		}
		if !commits(3) {
			t.Fatalf("warm-up; views:%s", feViews(f.feFleet))
		}
		// The view that ends without a commit.
		ended := f.engines[0].CurrentView()
		f.timeoutLive(feAll(n))
		if !commits(len(f.commits[0]) + 2) {
			t.Fatalf("after the view that ended; views:%s", feViews(f.feFleet))
		}
		var before ViewNumber
		for _, e := range f.engines {
			before = max(before, e.CurrentView())
		}
		// The ended view's block stands on the parent of a committed one.
		last := f.commits[0][len(f.commits[0])-1]
		beside := types.Hash{0xBE, byte(holders)}
		entry := p1QC(t, f.setup.keys, f.setup.vs, ended, beside, H2V4VoteSigningMessage(p1TestIdentity, ended, beside), 0, 1, 2, 3, 4)
		for i := range holders {
			f.store(i, last)
			f.chains[i].add(beside, f.parent[last])
			if err := f.dbs[i].Update(context.Background(), func(tx kv.RwTx) error {
				rec, err := LoadConsensusState(tx)
				if err != nil {
					return err
				}
				if rec.LastCommittedQC.View <= ended {
					t.Fatalf("precondition: node %d committed view %d, the view that ended is %d", i, rec.LastCommittedQC.View, ended)
				}
				rec.EntryQC = &entry
				return SaveConsensusState(tx, rec)
			}); err != nil {
				t.Fatal(err)
			}
		}
		f.pump()
		f.resetSigned()
		for i := range n {
			if f.startRuled(i, nil) {
				t.Fatalf("%d members with the certificate: node %d halted", holders, i)
			}
		}
		for i := range n {
			f.reimport(i)
		}
		for i := range n {
			if v, steps, ok := f.feWalk(feAll(n), i, before, 60); !ok {
				t.Fatalf("%d members with the certificate: node %d committed up to view %d after %d steps, want %d; views:%s",
					holders, i, v, steps, before, feViews(f.feFleet))
			}
		}
	}
}

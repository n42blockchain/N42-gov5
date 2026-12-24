// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// Genesis is the last commit while the head's headers lead down to it without a CommitQC.
// A marker, a block joined at, a CommitQC on the way or another genesis say that it is not;
// what is missing or unreadable says nothing, which is an error and not a yes.
func TestOnlyGenesisCommitted(t *testing.T) {
	genesis := ffHeader(t, 0, types.Hash{0xEE}, 0, nil)
	b1 := ffHeader(t, 1, genesis.Hash(), 1, nil)
	b2 := ffHeader(t, 2, b1.Hash(), 3, nil)
	qc := p1CommitQC(t, newTestSetup(t, 4), p1TestIdentity, 1, b1.Hash())
	onCommit := ffHeader(t, 2, b1.Hash(), 4, &qc)
	aboveCommit := ffHeader(t, 3, onCommit.Hash(), 5, nil)
	b2OfOther := ffHeader(t, 2, ffHeader(t, 1, types.Hash{0xBB}, 1, nil).Hash(), 3, nil)
	otherGenesis := ffHeader(t, 0, types.Hash{0xEF}, 0, nil)
	b1OfOther := ffHeader(t, 1, otherGenesis.Hash(), 1, nil)

	marker := func(raw []byte) func(tx kv.RwTx) error {
		return func(tx kv.RwTx) error {
			return tx.Put(modules.HeadBlockKey, []byte("HotStuffCommittedHead"), raw)
		}
	}
	for _, tc := range []struct {
		name     string
		head     types.Hash
		executed *block.Header // nil: no mark of an executed block
		change   func(tx kv.RwTx) error
		want     bool
		unknown  bool
	}{
		{name: "nothing executed", head: genesis.Hash(), want: true},
		{name: "block 1 executed", head: genesis.Hash(), executed: b1, want: true},
		{name: "two blocks executed, the head moved", head: b2.Hash(), executed: b2, want: true},
		{name: "a commit in the head's header", head: genesis.Hash(), executed: onCommit},
		{name: "a commit in a header below", head: genesis.Hash(), executed: aboveCommit},
		{name: "a marker", head: genesis.Hash(), change: marker(b1.Hash().Bytes())},
		{name: "a marker that cannot be read", head: genesis.Hash(), change: marker([]byte{1, 2})},
		{name: "joined from a snapshot", head: genesis.Hash(), change: func(tx kv.RwTx) error { return rawdb.WriteSnapshotPivot(tx, 1, b2.Hash()) }},
		{name: "another genesis", head: genesis.Hash(), executed: b1OfOther},
		{name: "a header is missing", head: genesis.Hash(), executed: b2OfOther, unknown: true},
		{name: "no head block", unknown: true},
		{name: "no row of genesis", head: genesis.Hash(), unknown: true, change: func(tx kv.RwTx) error { return rawdb.WriteCanonicalHash(tx, types.Hash{}, 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := memdb.NewTestDB(t)
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				for _, h := range []*block.Header{genesis, b1, b2, onCommit, aboveCommit, b2OfOther, otherGenesis, b1OfOther} {
					rawdb.WriteHeader(tx, h)
				}
				if err := rawdb.WriteCanonicalHash(tx, genesis.Hash(), 0); err != nil {
					return err
				}
				if tc.head != (types.Hash{}) {
					rawdb.WriteHeadBlockHash(tx, tc.head)
				}
				if tc.executed != nil {
					if err := rawdb.WriteQMDBApplied(tx, tc.executed.Number.Uint64(), tc.executed.Hash()); err != nil {
						return err
					}
				}
				if tc.change != nil {
					return tc.change(tx)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			chain := NewDBCommittedChain(context.Background(), db)
			got, err := chain.OnlyGenesisCommitted()
			if got != tc.want || (err != nil) != tc.unknown {
				t.Fatalf("%v, err %v; want %v, an error %v", got, err, tc.want, tc.unknown)
			}
			// The start rule of a member with a whole record says the same.
			e, _ := newP1Engine(t, newTestSetup(t, 4), 0)
			e.SetCommittedChain(chain)
			e.mu.Lock()
			defer e.mu.Unlock()
			if got, err := e.genesisIsLastCommit(); got != tc.want || (err != nil) != tc.unknown {
				t.Fatalf("the member: %v, err %v; want %v, an error %v", got, err, tc.want, tc.unknown)
			}
		})
	}
}

// risingMarker is a chain on which a commit is carried out while a check runs: the marker is
// head from the nth read on.
type risingMarker struct {
	*fakeCommittedChain
	reads, from int
	head        types.Hash
}

func (c *risingMarker) CommittedHead() (uint64, types.Hash, bool, error) {
	if c.reads++; c.reads == c.from {
		c.commit(c.head)
	}
	return c.fakeCommittedChain.CommittedHead()
}

// A commit, the first one too, is carried out while a check compares the known commits with
// the marker, between any two of its reads. On one chain that shows no second one.
func TestCommitIsCarriedOutDuringACheck(t *testing.T) {
	for from := 1; from <= 60; from++ {
		for _, start := range []int{0, 1} { // the marker before it, 0: none
			for _, known := range [][]int{{5}, {3, 5}, {5, 3}} {
				for _, committed := range []int{2, 3, 5} {
					r := newWaitingRig(t)
					r.chain = newFakeCommittedChain(p1TestIdentity.GenesisHash)
					r.grow(0xA0, p1TestIdentity.GenesisHash, 1, 6)
					if start != 0 {
						r.chain.commit(wcBlock(0xA0, start))
					}
					rising := &risingMarker{fakeCommittedChain: r.chain, head: wcBlock(0xA0, committed)}
					r.a.e.SetCommittedChain(rising)
					rising.reads, rising.from = 0, from
					for _, n := range known {
						r.commit(wcBlock(0xA0, n), ViewNumber(10*n))
					}
					for rising.reads < from {
						chVerdict(r.a.e, wcBlock(0xA0, 6))
					}
					r.want(fmt.Sprintf("read %d, marker %d, then %d, known %v", from, start, committed, known), wcBlock(0xA0, 6), headAllow, 0, types.Hash{})
				}
			}
		}
	}
}

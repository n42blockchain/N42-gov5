// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// needs are the blocks asked for in one round.
func (r *waitingRig) needs() []types.Hash {
	_, need, _ := r.a.e.WaitsForCommit()
	if h, ok := r.a.e.nextUnplacedCommit(); ok {
		need = append(need, h)
	}
	return need
}

// The lock, or the certificate of a proposal, is of a later view than a commit without a
// header, and is no commit itself. Votes above it wait, and both missing headers are asked
// for. Once the lock's headers are whole, the commit is on its chain, or the two are apart.
func TestLockAboveACommitWithoutAHeader(t *testing.T) {
	for _, onChain := range []bool{true, false} {
		t.Run(fmt.Sprintf("on one chain %v", onChain), func(t *testing.T) {
			r := newWaitingRig(t)
			r.a.e.mu.Lock()
			r.a.e.raisePersistedCommitted(&QuorumCertificate{View: 10, BlockHash: wcBlock(0xA0, 1)})
			r.a.e.mu.Unlock()
			k := wcBlock(0xB0, 200)
			if onChain {
				k = wcBlock(0xA0, 200)
			}
			r.commit(k, 200)
			lock, child := wcBlock(0xA0, 210), wcBlock(0xA0, 211)
			r.header(lock, 210, wcBlock(0xA0, 209))
			r.header(child, 211, lock)
			qc := p1VoteQC(t, r.a.setup, p1TestIdentity, 300, lock)
			r.a.e.mu.Lock()
			r.a.e.roundState.UpdateLockedQC(&qc)
			r.a.e.mu.Unlock()
			if need := r.needs(); !slices.Contains(need, k) || !slices.Contains(need, wcBlock(0xA0, 209)) {
				t.Fatalf("asked for %x", need)
			}
			r.want("a gap below the lock", child, headWait, 0, types.Hash{})
			for h := 209; h > 1; h-- { // but k's own header, where it is one of these
				if b := wcBlock(0xA0, h); b != k {
					r.header(b, uint64(h), wcBlock(0xA0, h-1))
				}
			}
			r.needs()
			if !onChain {
				r.want("the lock's chain leaves the commit out", child, headWait, 0, types.Hash{})
				r.a.e.mu.Lock()
				holds := slices.Clone(r.a.e.ch.later.holds)
				r.a.e.mu.Unlock()
				if len(holds) != 1 || holds[0].commit != k || holds[0].b != lock || holds[0].bView != 300 {
					t.Fatalf("holds %+v", holds)
				}
				return
			}
			r.want("the lock stands on the commit, whose own header is missing", child, headWait, 0, types.Hash{})
			r.header(k, 200, wcBlock(0xA0, 199))
			r.want("the lock stands on the commit", child, headAllow, 0, types.Hash{})
			r.want("another block", wcBlock(0xB0, 205), headWait, 0, types.Hash{})
		})
	}
}

// Without a marker, genesis is what a commit is compared with.
func TestLowerCommitAtGenesis(t *testing.T) {
	genesis := p1TestIdentity.GenesisHash
	for _, tc := range []struct {
		name    string
		onChain bool
		later   bool // a later commit's headers lead to genesis
	}{{"its header comes, on the chain", true, false}, {"its header comes, of another genesis", false, false},
		{"a later commit stands on it", true, true}, {"a later commit leaves it out", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := &waitingRig{t, aaNew(t, 0, 5000, 1), newFakeCommittedChain(genesis)}
			r.a.e.SetCommittedChain(r.chain)
			k, below := wcBlock(0xA0, 2), wcBlock(0xA0, 1)
			if !tc.onChain {
				k = wcBlock(0xB0, 2)
			}
			r.commit(k, 3)
			r.header(wcBlock(0xA0, 3), 3, wcBlock(0xA0, 2))
			r.want("without its header", wcBlock(0xA0, 1), headWait, 0, types.Hash{})
			if need := r.needs(); !slices.Contains(need, k) {
				t.Fatalf("asked for %x", need)
			}
			switch {
			case tc.later:
				r.commit(wcBlock(0xA0, 4), 5)
				r.header(wcBlock(0xA0, 4), 4, wcBlock(0xA0, 3))
				r.header(wcBlock(0xA0, 5), 5, wcBlock(0xA0, 4))
				r.header(below, 1, genesis)
				if tc.onChain {
					r.want("met, its own header is missing", wcBlock(0xA0, 5), headWait, 0, types.Hash{})
					r.header(k, 2, below)
					r.want("met", wcBlock(0xA0, 5), headAllow, 0, types.Hash{})
					return
				}
				r.want("a gap", wcBlock(0xA0, 5), headWait, 1, types.Hash{})
				r.header(wcBlock(0xA0, 2), 2, below)
				r.want("left out", wcBlock(0xA0, 5), headWait, 1, k)
			case tc.onChain:
				r.header(below, 1, genesis)
				r.header(k, 2, below)
				r.want("linked", wcBlock(0xA0, 3), headAllow, 0, types.Hash{})
			default:
				r.header(k, 2, wcBlock(0xB0, 1))
				r.header(wcBlock(0xB0, 1), 1, types.Hash{0xBB})
				r.want("of another genesis", wcBlock(0xA0, 3), headWait, 0, k)
			}
		})
	}
}

// A member that joined from a snapshot compares with the block it joined at.
func TestLowerCommitAtAJoinedMember(t *testing.T) {
	for _, onChain := range []bool{true, false} {
		r := joinedRig(t)
		k, forked := wcBlock(0xA0, 1002), types.Hash{}
		if !onChain {
			k = wcBlock(0xB0, 1002)
			forked = k
		}
		r.commit(k, 1600)
		r.want("without its header", wcBlock(0xA0, 1002), map[bool]headVerdict{true: headAllow, false: headWait}[onChain], 0, types.Hash{})
		if need := r.needs(); !onChain && !slices.Contains(need, k) {
			t.Fatalf("asked for %x", need)
		}
		if onChain {
			r.want("above it", wcBlock(0xA0, 1003), headAllow, 0, types.Hash{})
			continue
		}
		r.header(k, 1002, wcBlock(0xB0, 1001))
		r.want("beside the block it joined at", wcBlock(0xA0, 1002), headWait, 0, forked)
	}

	// A chain without a marker that isn't at genesis: no commit is taken as its base.
	r := newWaitingRig(t)
	r.chain.mu.Lock()
	r.chain.present, r.chain.head, r.chain.atGenesis = false, types.Hash{}, false
	r.chain.mu.Unlock()
	r.want("no marker", wcBlock(0xA0, 2), headWait, 0, types.Hash{})
}

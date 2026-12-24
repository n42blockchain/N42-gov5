// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// followerGateRig is a follower with the blocks 1 to 30 stored and executed, committed ones
// up to 20, and another chain that parts from it above parting.
type followerGateRig struct {
	*testing.T
	p          *p1Fixture
	f          *DecideFollower
	chain      *followerChainWithTx
	own, other []*block.Header
}

func newFollowerGateRig(t *testing.T, parting int, cert func(*p1Fixture, int, []*block.Header) *QuorumCertificate) *followerGateRig {
	r := &followerGateRig{T: t, p: newP1Fixture(t)}
	r.f, r.chain, r.own = resumeFixture(t, 20, 30, cert)
	r.other = slices.Clone(r.own[:parting+1])
	for n := parting + 1; n <= 30; n++ {
		h := r.p.child(r.other[n-1], ViewNumber(100+n), nil)
		h.Root = types.Hash{0xff}
		r.other = append(r.other, h)
	}
	r.store(func(tx kv.RwTx) error {
		for _, h := range r.own[1:21] {
			if err := rawdb.WriteCanonicalHash(tx, h.Hash(), h.Number.Uint64()); err != nil {
				return err
			}
		}
		return rawdb.WriteHotStuffCommittedHead(tx, r.own[20].Hash())
	})
	return r
}

func (r *followerGateRig) store(fn func(tx kv.RwTx) error) {
	r.Helper()
	if err := r.chain.db.Update(context.Background(), fn); err != nil {
		r.Fatal(err)
	}
}

func (r *followerGateRig) headers(hs ...*block.Header) {
	r.store(func(tx kv.RwTx) error {
		for _, h := range hs {
			rawdb.WriteHeader(tx, h)
		}
		return nil
	})
}

// decide hands the follower a Decide of h.
func (r *followerGateRig) decide(view ViewNumber, h *block.Header) {
	r.Helper()
	qc := r.p.commitQC(view, h.Hash(), []int{0, 1, 2}, true)
	if err := r.f.HandleMessage(decideGossip(r.T, r.f.identity, qc)); err != nil {
		r.Fatal(err)
	}
}

func (r *followerGateRig) restart() {
	r.Helper()
	f, err := NewDecideFollower(r.p.hs, r.chain, noopFollowerP2P{}, r.f.identity)
	if err != nil {
		r.Fatal(err)
	}
	r.Cleanup(f.Stop)
	r.f = f
}

// A block beside a certified one is not executed. In a certified range that is two commits,
// and then nothing is executed or committed any more.
func TestFollowerComparesBeforeABlockIsExecuted(t *testing.T) {
	for _, tc := range []struct {
		name            string
		same, certified bool
	}{{"the certified chain", true, true}, {"another chain", false, true}, {"another chain, not certified", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFollowerGateRig(t, 24, certAt(0, 0, nil, false))
			// The block at 27 is certified, and its headers are here down to 26.
			k := r.own[27]
			r.store(func(tx kv.RwTx) error {
				for _, h := range []*block.Header{r.own[25], r.own[24]} {
					if err := tx.Delete(modules.Headers, modules.HeaderKey(h.Number.Uint64(), h.Hash())); err != nil {
						return err
					}
				}
				return nil
			})
			r.chain.missing = map[types.Hash]bool{k.Hash(): true}
			r.decide(200, k)
			pulled := r.own[24:29]
			if !tc.same {
				pulled = r.other[24:29]
			}
			if tc.certified {
				var hashes []types.Hash
				for _, h := range pulled {
					hashes = append(hashes, h.Hash())
				}
				r.f.NoteCertifiedRange(hashes, hashes[len(hashes)-1])
			}
			executed, refused := 0, error(nil)
			lines := testlog.Lines(t, "level=error", func() {
				for _, h := range pulled {
					if refused = r.f.MayExecuteBlock(h); refused != nil {
						break
					}
					r.headers(h)
					executed++
				}
			})
			if tc.same {
				if executed != len(pulled) || len(lines) != 0 {
					t.Fatalf("%d executed, %v, %q", executed, refused, lines)
				}
				return
			}
			// The header at 26 names the certified chain's block at 25, where the other one parts.
			if want := map[bool]error{true: consensus.ErrMemberHalted, false: consensus.ErrBesideCommit}[tc.certified]; !errors.Is(refused, want) {
				t.Fatalf("refused with %v, want %v", refused, want)
			}
			if executed != 1 || (len(lines) == 1) != tc.certified {
				t.Fatalf("%d executed, lines %q", executed, lines)
			}
			// The certified chain itself goes on only while there is no second one.
			if err := r.f.MayExecuteBlock(r.own[25]); (err != nil) != tc.certified {
				t.Fatalf("the certified chain: %v", err)
			}
			r.chain.missing = nil
			r.f.retryPending()
			if n := len(r.chain.committed); (n == 0) != tc.certified {
				t.Fatalf("%d commits", n)
			}
		})
	}
}

// Certificates of blocks on two chains end the commits, in either order, and again after a
// start once both are here. The one of the executed chain is read from its headers.
func TestFollowerCertificatesOnTwoChains(t *testing.T) {
	for _, higher := range []bool{true, false} { // the other one is the higher of the two
		t.Run(fmt.Sprint(higher), func(t *testing.T) {
			r := newFollowerGateRig(t, 22, certAt(28, 26, []int{0, 1, 2}, true))
			other := r.other[24]
			if higher {
				other = r.other[29]
			}
			for start := range 2 {
				r.restart()
				if !r.f.CertifiedBlock(r.own[26].Hash()) {
					t.Fatal("the certificate in the executed headers is not known")
				}
				if err := r.f.MayExecuteBlock(r.own[30]); err != nil {
					t.Fatal(err)
				}
				if start == 0 {
					r.headers(r.other[23:30]...)
				}
				lines := testlog.Lines(t, "level=error", func() { r.decide(300, other) })
				if len(lines) == 0 || len(r.chain.committed) != 0 || r.f.PendingCount() != 0 {
					t.Fatalf("start %d: lines %q, %d commits, %d wait", start, lines, len(r.chain.committed), r.f.PendingCount())
				}
				if err := r.f.CommitExecuted(r.own[26].Hash()); err == nil || len(r.chain.committed) != 0 {
					t.Fatalf("start %d: committed: %v, %d", start, err, len(r.chain.committed))
				}
				if err := r.f.MayExecuteBlock(r.own[30]); !errors.Is(err, consensus.ErrMemberHalted) {
					t.Fatalf("start %d: %v", start, err)
				}
			}
		})
	}
}

// Certificates of one chain, at, below and above the last commit, change nothing.
func TestFollowerCertificatesOnOneChain(t *testing.T) {
	r := newFollowerGateRig(t, 22, certAt(28, 26, []int{0, 1, 2}, true))
	r.restart()
	for i, n := range []int{29, 20, 12, 24} {
		r.decide(ViewNumber(300-10*i), r.own[n])
	}
	if err := r.f.MayExecuteBlock(r.own[30]); err != nil {
		t.Fatal(err)
	}
	if len(r.chain.committed) != 4 {
		t.Fatalf("%d commits", len(r.chain.committed))
	}
}

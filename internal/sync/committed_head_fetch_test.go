// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"sync/atomic"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// markedChain is a boundChain with the committed-head marker at a height.
type markedChain struct {
	*boundChain
	committed uint64
}

func (c markedChain) HotStuffCommittedHead() (uint64, types.Hash, bool, error) {
	return c.committed, types.Hash{1}, true, nil
}

// headerCount counts the headers handed to the rule.
type headerCount struct{ atomic.Int32 }

func (c *headerCount) NotifyCommittedHeader(block.IHeader) { c.Add(1) }

// Within the interval of one hash the ordinary fetch and the rule's each do their work,
// in either order, and each is limited by itself. They share a request that is running.
func TestTheTwoFetchesDoNotStopEachOther(t *testing.T) {
	for _, ordinaryFirst := range []bool{true, false} {
		x := newBoundNet(t)
		b := sibling(boundRoot, 0)
		x.serve(b)
		c := &headerCount{}
		x.s.cfg.chain = markedChain{x.c, b.Number64().Uint64()}
		x.s.SetBlockImportNotifier(struct {
			*boundNamer
			CommittedHeaderNotifier
		}{x.n, c})
		for range 3 {
			if ordinaryFirst {
				x.s.FetchBlockByHash(b.Hash())
			}
			x.s.FetchForCommittedHead(b.Hash())
			if !ordinaryFirst {
				x.s.FetchBlockByHash(b.Hash())
			}
		}
		x.wait("the import", func() bool { return x.c.HasAppliedBlock(b.Hash(), 0) })
		x.wait("the header", func() bool { return c.Load() > 0 })
		settle()
		x.c.mu.Lock()
		inserts := x.c.inserts[b.Hash()]
		x.c.mu.Unlock()
		if inserts != 1 || c.Load() != 1 || len(x.asked) < 1 || len(x.asked) > 2 {
			t.Fatalf("ordinary first %v: %d inserts, the header handed on %d times, %d requests",
				ordinaryFirst, inserts, c.Load(), len(x.asked))
		}
	}
}

// A block fetched for the committed head rule is imported only above the committed
// head, wherever it comes from. An ordinary fetch imports as before, and so does every
// fetch where nobody takes headers.
func TestFetchForCommittedHead(t *testing.T) {
	for _, from := range []string{"peer", "stored", "waiting"} {
		for _, tc := range []struct {
			name    string
			below   bool
			fetch   func(*Service, types.Hash)
			want    int
			ranged  bool // a block whose height is known here is caught up to by a range
			noTaker bool
		}{
			{"at the committed head", true, (*Service).FetchForCommittedHead, 0, false, false},
			{"at it, nobody takes the header", true, (*Service).FetchForCommittedHead, 1, false, true},
			{"above it", false, (*Service).FetchForCommittedHead, 1, false, false},
			{"an ordinary fetch at it", true, (*Service).FetchBlockByHash, 1, false, false},
			{"a commit at it", true, (*Service).CatchUpToHash, 0, true, false},
			{"a commit at it, nobody takes the header", true, (*Service).CatchUpToHash, 1, true, true},
			{"a commit above it", false, (*Service).CatchUpToHash, 1, true, false},
			{"a parent to build on at it", true, (*Service).CatchUpToParent, 1, true, false},
		} {
			t.Run(from+"/"+tc.name, func(t *testing.T) {
				x := newBoundNet(t)
				headers := &headerCount{}
				if !tc.noTaker {
					x.s.SetBlockImportNotifier(struct {
						*boundNamer
						CommittedHeaderNotifier
					}{x.n, headers})
				}
				var ranged atomic.Uint64
				x.s.catchUpRunner = func(n uint64) bool { ranged.Store(n); return false } // the peer serves by hash only
				b := sibling(boundRoot, 0)
				n := b.Number64().Uint64()
				if !tc.below {
					n--
				}
				x.s.cfg.chain = markedChain{x.c, n}
				switch from {
				case "peer":
					x.serve(b)
				case "stored":
					x.c.mu.Lock()
					x.c.stored[b.Hash()], x.c.idle[b.Hash()] = b, true
					x.c.mu.Unlock()
				case "waiting":
					x.gossip(b)
					if !x.s.BlockBodyHere(b.Hash()) {
						t.Fatal("the body does not wait")
					}
				}
				tc.fetch(x.s, b.Hash())
				if tc.ranged && from != "peer" {
					x.wait("the range", func() bool { return ranged.Load() == b.Number64().Uint64() })
					return
				}
				if tc.want > 0 {
					x.wait("the import", func() bool { return x.c.HasAppliedBlock(b.Hash(), 0) })
				}
				settle()
				x.c.mu.Lock()
				defer x.c.mu.Unlock()
				if got := x.c.inserts[b.Hash()]; got != tc.want {
					t.Fatalf("%d inserts, want %d", got, tc.want)
				}
				if got := headers.Load(); (got > 0) != (tc.want == 0) {
					t.Fatalf("the header was handed on %d times", got)
				}
			})
		}
	}
}

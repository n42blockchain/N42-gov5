// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"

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

// A block fetched for the committed head rule is imported only above the committed
// head, wherever it comes from. An ordinary fetch imports as before.
func TestFetchForCommittedHead(t *testing.T) {
	for _, from := range []string{"peer", "stored", "waiting"} {
		for _, tc := range []struct {
			name     string
			below    bool
			ordinary bool
			want     int
		}{
			{"at the committed head", true, false, 0},
			{"above it", false, false, 1},
			{"an ordinary fetch at it", true, true, 1},
		} {
			t.Run(from+"/"+tc.name, func(t *testing.T) {
				x := newBoundNet(t)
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
				if tc.ordinary {
					x.s.FetchBlockByHash(b.Hash())
				} else {
					x.s.FetchForCommittedHead(b.Hash())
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
			})
		}
	}
}

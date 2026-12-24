// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/rlp"
)

// A member some views behind catches up under full blocks while the bound of all pots
// is reached: each block that is named has a transfer of its own. So it does when two
// more peers begin to send each block and don't go on.
func TestMemberBehindCatchesUp(t *testing.T) {
	const full = 300_000
	for _, tc := range []struct{ behind, stalling int }{{3, 0}, {5, 0}, {3, 2}, {5, 2}} {
		t.Run(fmt.Sprintf("%d views, %d stalling", tc.behind, tc.stalling), func(t *testing.T) {
			t.Parallel()
			x := newBoundNet(t)
			x.s.bodies.size, x.s.bodies.total = full, 8*full
			var held []*bodyCharge
			for i := range 8 {
				c := &bodyCharge{pid: peer.ID(fmt.Sprint("a peer ", i/2)), hash: types.Hash{1, byte(i)}, pot: potMembers}
				require.True(t, x.s.bodies.take(c, full, x.s.bodyFacts()))
				held = append(held, c)
			}
			var blocks []*block.Block
			wires := map[types.Hash][]byte{}
			parent := boundRoot
			for i := range tc.behind {
				enc := filledBlock(t, sibling(parent, i), full)
				b := new(block.Block)
				require.NoError(t, rlp.DecodeBytes(enc, b))
				var wire bytes.Buffer
				require.NoError(t, writeEncodedBlockChunk(&wire, types.Hash{}, b, enc))
				wires[b.Hash()] = wire.Bytes()
				x.view(uint64(11+i), b)
				blocks, parent = append(blocks, b), b
			}
			for range tc.stalling {
				x.connect(func(st network.Stream) {
					defer func() { _ = st.Reset() }()
					var hash types.Hash
					_, _ = st.Read(hash[:])
					_, _ = st.Write(wires[hash][:len(wires[hash])/2])
					_, _ = st.Read(hash[:]) // until the reader ends it
				})
			}
			x.serve(blocks...)
			for _, b := range blocks {
				require.ErrorIs(t, pushCheck(x.s, "a member", b.Header().(*block.Header)), errHeaderNotTaken)
			}
			start := time.Now()
			x.n.quietly(blocks[len(blocks)-1], true)
			x.n.enter(uint64(11+tc.behind), 23)
			require.Eventually(t, func() bool {
				for _, b := range blocks {
					if !x.c.HasAppliedBlock(b.Hash(), 0) {
						return false
					}
				}
				return true
			}, 30*time.Second, 5*time.Millisecond)
			t.Log("caught up after ", time.Since(start))
			for _, c := range held {
				x.s.bodyDone(c)
			}
			x.wait("the end of the charges", func() bool {
				x.s.bodies.mu.Lock()
				defer x.s.bodies.mu.Unlock()
				return len(x.s.bodies.charges) == 0
			})
		})
	}
}

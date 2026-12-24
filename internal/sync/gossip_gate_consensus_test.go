// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/rlp"
)

// TestGossipGateWithRealConsensusLayer: the gate with the consensus service of a
// member and with the follower of a node without a key: leader, seal, window and
// certificate are theirs.
func TestGossipGateWithRealConsensusLayer(t *testing.T) {
	for _, member := range []bool{true, false} {
		name := "follower"
		if member {
			name = "member"
		}
		t.Run(name, func(t *testing.T) {
			x := newFollowedNet(t)
			x.s.cfg.initialSync = syncUFakeChecker{}
			if member {
				x.hs.Authorize(x.com.vals[0].Address, x.com.keys[0])
				require.NoError(t, x.hs.InitEngineFromConfig())
				require.NoError(t, x.hs.EnableH2V4(x.id))
				svc := hotstuff.NewService(x.hs, nil, nil, "gossip", "rpc")
				t.Cleanup(svc.Stop)
				x.s.SetBlockImportNotifier(svc)
			}
			g := &gossipGate{t: t, s: x.s}
			pid := peer.ID("a peer")
			send := func(b *block.Block) pubsub.ValidationResult {
				enc, err := rlp.EncodeToBytes(b)
				require.NoError(t, err)
				return g.sendRaw(pid, enc)
			}
			changed := func(b *block.Block, change func(h *block.Header)) *block.Block {
				h := block.CopyHeader(b.Header().(*block.Header))
				h.Extra = append([]byte(nil), h.Extra...)
				change(h)
				h.ResetHashCache()
				return block.NewBlock(h, nil).(*block.Block)
			}

			good := x.block(boundRoot, 10, 0, nil)
			require.Equal(t, pubsub.ValidationReject, send(changed(good, func(h *block.Header) { h.Coinbase = x.com.vals[3].Address })))
			require.Equal(t, pubsub.ValidationReject, send(changed(good, func(h *block.Header) { h.GasUsed++ })))
			require.Equal(t, pubsub.ValidationReject, send(changed(good, func(h *block.Header) { h.Extra = h.Extra[:20] })))
			require.Equal(t, pubsub.ValidationAccept, send(good))
			require.Equal(t, pubsub.ValidationIgnore, send(good))

			// Far above this node's view only the right certificate leads there.
			other := types.Hash{9}
			wrong := x.cert(199, other)
			wrong.BlockHash = types.Hash{8}
			require.Equal(t, pubsub.ValidationIgnore, send(x.block(boundRoot, 200, 1, nil)))
			require.Equal(t, pubsub.ValidationIgnore, send(x.block(boundRoot, 200, 2, wrong)))
			require.Equal(t, pubsub.ValidationAccept, send(x.block(boundRoot, 200, 3, x.cert(199, other))))

			// The leader of view 10 is validator 2, and the push of its own block
			// has a lane when that view is near.
			c := x.s.headerViewGate().(blockSealChecker)
			index, ok := c.LeaderIndex(10)
			require.True(t, ok)
			require.Equal(t, 2, index)
			first, _ := c.NearViews()
			lead, _ := c.LeaderIndex(first)
			x.s.SetMemberPeers([]peer.ID{pid}, map[peer.ID]int{pid: lead})
			h, r := x.s.cheapHeaderCheck(x.block(boundRoot, first, 4, nil).Header().(*block.Header), false)
			require.Nil(t, r)
			require.Equal(t, first != 0, x.s.pushesOwnBlock(pid, h))
		})
	}
}

// TestFollowerWindowFollowsCommits: a block far below the last commit isn't
// passed on, and the view of the last commit moves the upper end.
func TestFollowerWindowFollowsCommits(t *testing.T) {
	x := newFollowedNet(t)
	x.s.cfg.initialSync = syncUFakeChecker{}
	g := &gossipGate{t: t, s: x.s}
	x.decide(100, sibling(boundRoot, 5))
	for view, want := range map[uint64]pubsub.ValidationResult{
		83: pubsub.ValidationIgnore, 84: pubsub.ValidationAccept, 150: pubsub.ValidationAccept, 151: pubsub.ValidationIgnore,
	} {
		enc, err := rlp.EncodeToBytes(x.block(boundRoot, view, 0, nil))
		require.NoError(t, err)
		require.Equal(t, want, g.sendRaw("a peer", enc), "view %d", view)
	}
}

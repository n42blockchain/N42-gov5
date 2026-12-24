// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"context"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/p2p/peers"
	"github.com/n42blockchain/N42/internal/p2p/peers/scorers"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// recordingNet is a network without peers. It records what the chain sends: it
// is asked for its peers before a direct push, and gets the block to gossip.
type recordingNet struct {
	p2p.P2P
	peers    *peers.Status
	pushes   int
	gossiped chan []byte
}

func (n *recordingNet) Encoding() encoder.NetworkEncoding { return encoder.SszNetworkEncoder{} }
func (n *recordingNet) Peers() *peers.Status              { n.pushes++; return n.peers }
func (n *recordingNet) BroadcastBlock(_ context.Context, data []byte) error {
	n.gossiped <- data
	return nil
}

// recordingHS records the blocks handed to consensus for a proposal, and those
// reported as written.
type recordingHS struct {
	leadHSEngine
	proposed, persisted []types.Hash
}

func (e *recordingHS) NotifyBlockSealed(hash, _ types.Hash) { e.proposed = append(e.proposed, hash) }
func (e *recordingHS) NotifyBlockPersisted(hash, _, _ types.Hash) {
	e.persisted = append(e.persisted, hash)
}

// TestLeaderWithAWrongIndexLosesOneBlock: an index entry of the builder's tree
// names the slot of another key, which the reload cannot see. With the default
// settings the leader's own write refuses the block built on it, before
// anything reaches the network or consensus. The next build on the same parent
// is right, is stored and goes out, and so does the one after it.
func TestLeaderWithAWrongIndexLosesOneBlock(t *testing.T) {
	if PushBeforeWrite() || ProposeBeforeWrite() || LeaderWriteAsyncOn() || internal.MinerAdoptAppends() {
		t.Skip("needs the default settings")
	}
	ctx := context.Background()
	eng := &recordingHS{}
	f := mnTNewChainFixtureWithEngine(t, eng, func(cfg *params.ChainConfig, _ conf.GenesisAlloc) { cfg.StateScheme = "qmdb" })
	net := &recordingNet{gossiped: make(chan []byte, 8), peers: peers.NewStatus(ctx, &peers.StatusConfig{
		PeerLimit: 4, ScorerParams: &scorers.Config{}})}
	chain, err := internal.NewBlockChain(ctx, f.Chain.CurrentBlock(), eng, f.DB, net, f.Config)
	require.NoError(t, err)
	f.Chain = chain.(*internal.BlockChain)
	leadInstallQMDB(t, f)

	pool := &mnTStubTxsPool{}
	w := leadWorker(t, f, pool)
	// lead is one view of this leader: build on parent, then handle the seal.
	lead := func(parent types.Hash, nonce, value uint64) block.IBlock {
		t.Helper()
		f.nonces[f.Senders[0]] = nonce
		pool.pending = mnTByAddr(f.Senders[0], f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(value)))
		require.NoError(t, w.commitWork(nil, false, int64(f.Chain.CurrentBlock().Time())+10, parent, false, time.Time{}))
		tk := <-w.taskCh
		require.Len(t, tk.block.Transactions(), 1)
		require.Equal(t, parent, tk.block.ParentHash())
		w.mu.Lock()
		w.pendingTasks[w.engine.SealHash(tk.block.Header())] = tk
		w.mu.Unlock()
		w.handleSealed(tk.block)
		return tk.block
	}
	sent := func(want block.IBlock) {
		t.Helper()
		var got block.Block
		require.NoError(t, rlp.DecodeBytes(<-net.gossiped, &got))
		require.Equal(t, want.Hash(), got.Hash())
	}

	parent := f.Chain.CurrentBlock().Hash()
	f.swapIndexEntry(t, f.Senders[0], f.Senders[3])
	refused := lead(parent, 0, 1_000)
	require.Zero(t, net.pushes, "the refused block was pushed")
	require.Empty(t, eng.proposed, "the refused block was proposed")
	require.Empty(t, eng.persisted)
	require.False(t, f.Chain.HasBlock(refused.Hash(), 1), "the refused block is stored")
	require.False(t, f.Chain.BadSibling(refused.Hash()), "the refused block is marked bad")
	require.True(t, f.Chain.AppliedHeadIsExactly(parent, 0))

	second := lead(parent, 0, 2_000)
	require.NotEqual(t, refused.Hash(), second.Hash())
	require.Equal(t, []types.Hash{second.Hash()}, eng.proposed)
	require.Equal(t, []types.Hash{second.Hash()}, eng.persisted)
	require.Equal(t, 1, net.pushes)
	sent(second) // the first block that was gossiped at all
	require.True(t, f.Chain.AppliedHeadIsExactly(second.Hash(), 1))
	require.NoError(t, f.Chain.CommitToCanonical(second.Hash()))

	third := lead(second.Hash(), 1, 3_000)
	require.Equal(t, []types.Hash{second.Hash(), third.Hash()}, eng.proposed)
	sent(third)
	require.True(t, f.Chain.AppliedHeadIsExactly(third.Hash(), 2))
}

// swapIndexEntry points a's entry in the builder's index at b's slot.
func (f *mnTChainFixture) swapIndexEntry(t *testing.T, a, b types.Address) {
	t.Helper()
	require.NoError(t, f.DB.View(context.Background(), func(tx kv.Tx) error {
		rc, err := f.Chain.NewMinerRootComputer(tx, types.Hash{})
		require.NoError(t, err)
		tree := rc.(*commitment.QMDBRootComputer).Tree()
		ref := qmdb.New()
		ref.SetIndex(qmdb.NewMapIndex())
		ref.SetCold(qmdb.ColdReaderFromGetter(tx))
		ref.SetLeafStore(qmdb.LeafStoreFromGetter(tx))
		require.NoError(t, ref.LoadFrom(tx))
		wrong := qmdb.NewMapIndex()
		require.True(t, ref.IndexRange(func(k qmdb.Hash, slot uint64) bool { wrong.Put(k, slot); return true }))
		slot, ok := wrong.Get(qmdb.Hash(commitment.AccountKeyHash(b)))
		require.True(t, ok)
		wrong.Put(qmdb.Hash(commitment.AccountKeyHash(a)), slot)
		tree.SetIndex(wrong)
		return nil
	}))
}

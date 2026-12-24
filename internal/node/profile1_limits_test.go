// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/params"
)

// The bound on a body's entries is above the number of transactions that fit
// into the fixed gas limit, and finite.
func TestProfile1MaxBodyEntries(t *testing.T) {
	for _, limit := range []uint64{30_000_000, 480_000_000, 13_692_000_000} {
		n := profile1MaxBodyEntries(limit)
		require.GreaterOrEqual(t, n, limit/params.TxBaseCostEIP2780)
		require.LessOrEqual(t, n, limit/1000)
	}
}

// A block with as many of the smallest transactions as the gas limit holds goes
// through the decoder with the bounds of the chain, and one with more entries than
// the bound doesn't.
func TestFullBlockOfSmallestTransactions(t *testing.T) {
	gossip, chunk := encoder.MaxGossipSize, encoder.MaxBlockChunkSize
	t.Cleanup(func() {
		encoder.MaxGossipSize, encoder.MaxBlockChunkSize = gossip, chunk
		block.SetMaxBodyEntries(0)
		p2p.ConfigureProfile1Topics(false)
	})
	const gasLimit = 480_000_000
	applyProfile1Limits(&params.ChainConfig{ChainID: big.NewInt(1), N42Profile: params.N42Profile1,
		HotStuff: &params.HotStuffConfig{MaxBlockBytes: 64 << 20, GasLimit: gasLimit}})
	one := uint256.NewInt(1)
	tx, err := transaction.NewTx(&transaction.LegacyTx{GasPrice: one, Gas: params.TxBaseCostEIP2780, To: &types.Address{1},
		Value: new(uint256.Int), V: uint256.NewInt(37), R: one, S: one}).EthEncoded()
	require.NoError(t, err)
	encode := func(n uint64) []byte {
		txs := make([][]byte, n)
		for i := range txs {
			txs[i] = tx
		}
		enc, err := rlp.EncodeToBytes([]interface{}{&block.Header{Number: one, Difficulty: new(uint256.Int), BaseFee: one},
			txs, []*block.Verify{}, []*block.Reward{}})
		require.NoError(t, err)
		require.Less(t, uint64(len(enc)), encoder.MaxBlockChunkSize)
		return enc
	}
	const most = gasLimit / params.TxBaseCostEIP2780
	var full block.Block
	require.NoError(t, rlp.DecodeBytes(encode(most), &full))
	require.Len(t, full.Transactions(), int(most))
	require.ErrorIs(t, rlp.DecodeBytes(encode(profile1MaxBodyEntries(gasLimit)+1), new(block.Block)), rlp.ErrListLimit)
}

// G5: on Profile 1 a direct consensus stream is bounded by the consensus
// message cap, not by the (64 MiB) block gossip cap.
func TestHotstuffAdapterProfile1StreamCap(t *testing.T) {
	p1 := &params.ChainConfig{ChainID: big.NewInt(1), N42Profile: params.N42Profile1}
	a := newHotstuffP2PAdapterFor(nil, p1)
	require.Equal(t, int64(hotstuff.MaxConsensusWireMsg), a.streamLimit)

	_, err := readRotorStreamLimit(bytes.NewReader(make([]byte, hotstuff.MaxConsensusWireMsg+1)), a.streamLimit)
	require.Error(t, err)
	data, err := readRotorStreamLimit(bytes.NewReader(make([]byte, hotstuff.MaxConsensusWireMsg)), a.streamLimit)
	require.NoError(t, err)
	require.Len(t, data, hotstuff.MaxConsensusWireMsg)

	legacy := newHotstuffP2PAdapterFor(nil, &params.ChainConfig{ChainID: big.NewInt(1)})
	require.Zero(t, legacy.streamLimit, "legacy chain keeps the gossip cap")
}

// B15 + §3: applyProfile1Limits raises the block bound to maxBlockBytes and
// pins the anchor mode; a legacy chain is left untouched.
func TestApplyProfile1Limits(t *testing.T) {
	gossip, chunk := encoder.MaxGossipSize, encoder.MaxBlockChunkSize
	t.Cleanup(func() { encoder.MaxGossipSize, encoder.MaxBlockChunkSize = gossip, chunk })

	t.Cleanup(func() { p2p.ConfigureProfile1Topics(false) })

	applyProfile1Limits(&params.ChainConfig{ChainID: big.NewInt(1)})
	require.Equal(t, gossip, encoder.MaxGossipSize)
	require.Equal(t, chunk, encoder.MaxBlockChunkSize)
	require.True(t, p2p.IsGossipTopic(p2p.BlobSidecarTopicFormat), "legacy chain keeps blob_sidecar")

	// The anchor pin is process-wide and cannot be undone; no other test of
	// this package depends on the anchor mode.
	cfg := &params.ChainConfig{ChainID: big.NewInt(1), N42Profile: params.N42Profile1,
		HotStuff: &params.HotStuffConfig{MaxBlockBytes: 64 << 20, GasLimit: 480_000_000}}
	t.Cleanup(func() { block.SetMaxBodyEntries(0) })
	applyProfile1Limits(cfg)
	require.Equal(t, uint64(64<<20), encoder.MaxGossipSize)
	require.Equal(t, uint64(64<<20), encoder.MaxBlockChunkSize)
	require.Equal(t, uint64(64<<20), encoder.MaxWireMessageSize())
	require.Equal(t, syncanchor.Enforce, syncanchor.Current())
	// G2/AM34: only the G2 topics on Profile 1.
	require.False(t, p2p.IsGossipTopic(p2p.BlobSidecarTopicFormat))
	require.False(t, p2p.IsGossipTopic(p2p.ZKProofTopicFormat))
	require.True(t, p2p.IsGossipTopic(p2p.HotStuffConsensusTopicFormat))
}

// fakeCohortP2P satisfies p2p.P2P; cohortPublisher never calls it.
type fakeCohortP2P struct{ p2p.P2P }

// G2/AM34: on Profile 1 the cohort relay gets no gossip layer, so it neither
// subscribes to nor publishes on the cohort topics; other chains keep it.
func TestCohortPublisherProfile1(t *testing.T) {
	t.Cleanup(func() { p2p.ConfigureProfile1Topics(false) })
	pub := fakeCohortP2P{}
	require.Nil(t, cohortPublisher(nil))
	require.NotNil(t, cohortPublisher(pub))
	p2p.ConfigureProfile1Topics(true)
	require.Nil(t, cohortPublisher(pub))
	require.False(t, p2p.IsGossipTopic(p2p.MobileCohortRevealTopicFormat))
	require.True(t, p2p.IsGossipTopic(p2p.MobilePacketTopicFormat))
	require.True(t, p2p.IsGossipTopic(p2p.MobileRegistrationTopicFormat))
}

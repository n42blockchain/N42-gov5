//go:build n42el

package handlers

import (
	"context"
	"testing"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/depshim/freezeblocks"
	"github.com/n42blockchain/N42/internal/cl/depshim/ssz"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/sentinel/communication/ssz_snappy"
	"github.com/n42blockchain/N42/internal/cl/sentinel/handshake"
	"github.com/n42blockchain/N42/lib/kv"
)

// blockChain holds slots 5 (the anchor, header only), 6 and 8; the root of a slot is its number.
// Slot 6 has a payload that slot 8 did not build on.
type blockChain struct {
	forkchoice.ForkChoiceStorageReader
}

func (c blockChain) Ancestor(r common.Hash, slot uint64) forkchoice.ForkChoiceNode {
	for h, ok := c.GetHeader(r); ok && h.Slot > slot; h, ok = c.GetHeader(r) {
		r = h.ParentRoot
	}
	return forkchoice.ForkChoiceNode{Root: r}
}

func (blockChain) GetHeader(r common.Hash) (*cltypes.BeaconBlockHeader, bool) {
	parent, ok := map[byte]byte{5: 4, 6: 5, 8: 6}[r[0]]
	return &cltypes.BeaconBlockHeader{Slot: uint64(r[0]), ParentRoot: common.Hash{parent}}, ok
}

func (blockChain) GetBlock(r common.Hash) (*cltypes.SignedBeaconBlock, bool) {
	if r[0] != 6 && r[0] != 8 {
		return nil, false
	}
	b := cltypes.NewSignedBeaconBlock(&clparams.MainnetBeaconConfig, clparams.Phase0Version)
	b.Block.Slot = uint64(r[0])
	return b, true
}

func (blockChain) HasEnvelope(r common.Hash) bool { return r[0] != 5 }

func (blockChain) ReadEnvelopeFromDisk(r common.Hash) (*cltypes.SignedExecutionPayloadEnvelope, error) {
	e := &cltypes.SignedExecutionPayloadEnvelope{Message: cltypes.NewExecutionPayloadEnvelope(&clparams.MainnetBeaconConfig)}
	e.Message.BeaconBlockRoot = r
	return e, nil
}

// anchorStore gives the block of slot 5 once it is held.
type anchorStore struct {
	freezeblocks.NoopBeaconSnapshotReader
	held bool
}

func (a *anchorStore) ReadBlockByRoot(_ context.Context, _ kv.Tx, r common.Hash) (*cltypes.SignedBeaconBlock, error) {
	if !a.held || r[0] != 5 {
		return nil, nil
	}
	b := cltypes.NewSignedBeaconBlock(&clparams.MainnetBeaconConfig, clparams.Phase0Version)
	b.Block.Slot = 5
	return b, nil
}

type blockStream struct{ columnStream }

type blockConn struct{ network.Conn }

func (*blockStream) Conn() network.Conn    { return blockConn{} }
func (blockConn) RemotePeer() peer.ID      { return "p" }
func (*blockStream) Protocol() protocol.ID { return "blocks" }

func rangeHandlers(t *testing.T) (*ConsensusHandlers, *anchorStore) {
	cfg := &clparams.MainnetBeaconConfig
	if clparams.GetBeaconConfig() == nil {
		clparams.InitGlobalStaticConfig(cfg, &clparams.CaplinConfig{})
	}
	h := handshake.New(t.Context(), columnClock{}, cfg, nil, nil)
	h.SetStatus(&cltypes.Status{HeadRoot: common.Hash{8}, HeadSlot: 8})
	anchor := new(anchorStore)
	return &ConsensusHandlers{ctx: t.Context(), hs: h, beaconConfig: cfg, ethClock: columnClock{}, forkChoiceReader: blockChain{}, beaconDB: anchor, rateLimiter: newPeerRateLimiter()}, anchor
}

// ask sends req to the handler and returns what next reads from each answer.
func ask(t *testing.T, req ssz.Marshaler, handler func(network.Stream) error, next func(*blockStream) uint64) (got []uint64) {
	t.Helper()
	s := new(blockStream)
	require.NoError(t, ssz_snappy.EncodeAndWrite(s, req))
	require.NoError(t, handler(s))
	for s.buf.Len() > 0 {
		require.Equal(t, []byte{SuccessfulResponsePrefix, 2, 0, 0, 0}, s.buf.Next(5))
		got = append(got, next(s))
	}
	return got
}

func TestServeBlocks(t *testing.T) {
	c, anchor := rangeHandlers(t)
	next := func(s *blockStream) uint64 {
		b := cltypes.NewSignedBeaconBlock(c.beaconConfig, clparams.Phase0Version)
		require.NoError(t, ssz_snappy.DecodeAndReadNoForkDigest(s, b, clparams.Phase0Version))
		return b.Block.Slot
	}
	for _, x := range []struct {
		start, count uint64
		want         []uint64
	}{{6, 1, []uint64{6}}, {5, 4, []uint64{6, 8}}, {7, 1, nil}, {7, 1000, []uint64{8}}, {9, 4, nil}, {1, 2, nil}} {
		require.Equal(t, x.want, ask(t, &cltypes.BeaconBlocksByRangeRequest{StartSlot: x.start, Count: x.count, Step: 1}, c.beaconBlocksByRangeHandler, next))
	}
	roots := solid.NewHashList(100)
	roots.Append(common.Hash{5})
	roots.Append(common.Hash{9})
	roots.Append(common.Hash{8})
	require.Equal(t, []uint64{8}, ask(t, roots, c.beaconBlocksByRootHandler, next))
	anchor.held = true
	require.Equal(t, []uint64{5, 8}, ask(t, roots, c.beaconBlocksByRootHandler, next))
	require.Equal(t, []uint64{5}, ask(t, &cltypes.BeaconBlocksByRangeRequest{StartSlot: 5, Count: 1, Step: 1}, c.beaconBlocksByRangeHandler, next))
}

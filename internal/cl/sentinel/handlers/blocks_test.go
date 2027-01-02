//go:build n42el

package handlers

import (
	"testing"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/sentinel/communication/ssz_snappy"
	"github.com/n42blockchain/N42/internal/cl/sentinel/handshake"
)

// blockChain holds slots 5 (the anchor, header only), 6 and 8; the root of a slot is its number.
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

type blockStream struct{ columnStream }

type blockConn struct{ network.Conn }

func (*blockStream) Conn() network.Conn    { return blockConn{} }
func (blockConn) RemotePeer() peer.ID      { return "p" }
func (*blockStream) Protocol() protocol.ID { return "blocks" }

func TestServeBlocksByRange(t *testing.T) {
	cfg := &clparams.MainnetBeaconConfig
	if clparams.GetBeaconConfig() == nil {
		clparams.InitGlobalStaticConfig(cfg, &clparams.CaplinConfig{})
	}
	h := handshake.New(t.Context(), columnClock{}, cfg, nil, nil)
	h.SetStatus(&cltypes.Status{HeadRoot: common.Hash{8}, HeadSlot: 8})
	c := ConsensusHandlers{ctx: t.Context(), hs: h, beaconConfig: cfg, ethClock: columnClock{}, forkChoiceReader: blockChain{}, rateLimiter: newPeerRateLimiter()}
	for _, x := range []struct {
		start, count uint64
		want         []uint64
	}{{6, 1, []uint64{6}}, {5, 4, []uint64{6, 8}}, {7, 1, nil}, {7, 1000, []uint64{8}}, {9, 4, nil}, {1, 2, nil}} {
		s := new(blockStream)
		if err := ssz_snappy.EncodeAndWrite(s, &cltypes.BeaconBlocksByRangeRequest{StartSlot: x.start, Count: x.count, Step: 1}); err != nil {
			t.Fatal(err)
		}
		if err := c.beaconBlocksByRangeHandler(s); err != nil {
			t.Fatal(err)
		}
		for _, slot := range x.want {
			if p := s.buf.Next(5); len(p) != 5 || p[0] != SuccessfulResponsePrefix || p[1] != 2 {
				t.Fatalf("%d+%d: prefix %x before slot %d", x.start, x.count, p, slot)
			}
			b := cltypes.NewSignedBeaconBlock(cfg, clparams.Phase0Version)
			if err := ssz_snappy.DecodeAndReadNoForkDigest(s, b, clparams.Phase0Version); err != nil || b.Block.Slot != slot {
				t.Fatalf("%d+%d: slot %d, want %d: %v", x.start, x.count, b.Block.Slot, slot, err)
			}
		}
		if s.buf.Len() != 0 {
			t.Fatalf("%d+%d: %d bytes too many", x.start, x.count, s.buf.Len())
		}
	}
}

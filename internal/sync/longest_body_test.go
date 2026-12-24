// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/holiman/uint256"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	v11 "github.com/n42blockchain/N42/internal/sync/v11"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/params"
)

// configChain is a chain with a config of its own.
type configChain struct {
	*rangeChainStub
	cfg *params.ChainConfig
}

func (c configChain) Config() *params.ChainConfig { return c.cfg }

// The account counts with the longest block at the gas limit of the chain.
func TestBodyBoundOfTheChain(t *testing.T) {
	for _, tc := range []struct {
		profile, gas, full uint64
	}{
		{params.N42Profile1, 30_000_000, 3_131_072},
		{params.N42Profile1, 480_000_000, 48_131_072},
		{params.N42Profile1, 1 << 40, encoder.MaxBlockChunkSize},
		{params.N42Profile1, 0, encoder.MaxBlockChunkSize},
		{0, 30_000_000, encoder.MaxBlockChunkSize},
	} {
		cfg := &params.ChainConfig{N42Profile: tc.profile, HotStuff: &params.HotStuffConfig{GasLimit: tc.gas}}
		s, err := NewService(context.Background(), WithP2P(newFakeP2PWithHost(t)), WithChainService(configChain{newServiceTestChain(), cfg}))
		require.NoError(t, err)
		require.Equal(t, tc.full, s.bodies.full(), "%d gas", tc.gas)
		require.Equal(t, 8*tc.full, s.bodies.most())
		s.cancel()
	}
}

// gasNet is a node in view 10 of a chain with the gas limit, and a header of it.
func gasNet(t *testing.T, gas uint64) (*boundNet, *gossipGate, *block.Header) {
	gossip, chunk := encoder.MaxGossipSize, encoder.MaxBlockChunkSize
	t.Cleanup(func() { encoder.MaxGossipSize, encoder.MaxBlockChunkSize = gossip, chunk })
	encoder.SetMaxBlockBytes(params.Profile1MaxBlockBytes)
	x := newBoundNet(t)
	x.s.cfg.chain = gasLimitChain{x.c, gas}
	x.s.cfg.initialSync = syncUFakeChecker{}
	x.s.bodies.size = x.s.longestBody()
	h := block.CopyHeader(family(1)[0].Header().(*block.Header))
	h.GasLimit = gas
	return x, &gossipGate{t: t, s: x.s, names: x.n}, h
}

// Full blocks of zero calldata and of small transfers are taken on every road.
func TestFullBlocksOfTheChainAreTaken(t *testing.T) {
	to, sig := types.Address{1}, new(uint256.Int).SetAllOne()
	legacy := func(gas uint64, data []byte) *transaction.Transaction {
		return transaction.NewTx(&transaction.LegacyTx{GasPrice: uint256.NewInt(2e9), Gas: gas, To: &to, Value: uint256.NewInt(1),
			Data: data, V: uint256.NewInt(27), R: sig, S: sig})
	}
	for _, gas := range []uint64{30_000_000, 480_000_000} {
		var zeros, transfers []*transaction.Transaction
		for left := gas; left >= 1<<24; left -= 1 << 24 {
			zeros = append(zeros, legacy(1<<24, make([]byte, (1<<24-21000)/64)))
		}
		for range gas / 21000 {
			transfers = append(transfers, legacy(21000, nil))
		}
		for name, txs := range map[string][]*transaction.Transaction{"zero calldata": zeros, "transfers": transfers} {
			for _, road := range []string{"topic", "push", "by hash"} {
				x, g, h := gasNet(t, gas)
				b := block.NewBlock(h, txs).(*block.Block)
				x.view(10, b)
				switch road {
				case "topic":
					enc, err := rlp.EncodeToBytes(b)
					require.NoError(t, err)
					require.Equal(t, pubsub.ValidationAccept, g.sendRaw("a peer", enc), "%s, %d gas", name, gas)
				case "push":
					x.pushStream(b)
				case "by hash":
					x.serve(b)
					x.s.FetchBlockByHash(b.Hash())
				}
				if road != "topic" {
					require.Eventually(t, func() bool { return x.has(b) }, 20*time.Second, 5*time.Millisecond, "%s by %s, %d gas", name, road, gas)
				}
			}
		}
	}
}

// longBlock encodes h with zero bytes that make it size bytes long.
func longBlock(t *testing.T, h *block.Header, size int) (*block.Block, []byte) {
	t.Helper()
	data := make([]byte, size-2000)
	for {
		b := block.NewBlock(h, []*transaction.Transaction{transaction.NewTx(&transaction.LegacyTx{GasPrice: uint256.NewInt(1),
			Value: uint256.NewInt(0), Data: data, V: uint256.NewInt(27), R: uint256.NewInt(1), S: uint256.NewInt(1)})}).(*block.Block)
		enc, err := rlp.EncodeToBytes(b)
		require.NoError(t, err)
		if len(enc) == size {
			return b, enc
		}
		data = make([]byte, len(data)+size-len(enc))
	}
}

// A block one byte longer than any valid one gives way at its header, on every road,
// before its body is charged or read. Neither its hash nor its peer is marked, and the
// block is fetched when it is named.
func TestLongBodyGivesWayAtItsHeader(t *testing.T) {
	for _, gas := range []uint64{30_000_000, 480_000_000} {
		t.Run(strconv.FormatUint(gas, 10), func(t *testing.T) { longBodyGivesWay(t, gas) })
	}
}

func longBodyGivesWay(t *testing.T, gas uint64) {
	full := int(params.Profile1LongestBlock(gas, params.Profile1MaxBlockBytes))
	for _, over := range []int{0, 1} {
		x, g, h := gasNet(t, gas)
		b, enc := longBlock(t, h, full+over)
		x.view(10, b)
		var wire bytes.Buffer
		require.NoError(t, writeEncodedBlockChunk(&wire, types.Hash{}, b, enc))

		_, charge, err := x.s.pushedHeaderCheck(context.Background(), "a peer", b.Header().(*block.Header), uint64(len(enc)))
		if over == 0 {
			require.NoError(t, err)
			x.s.bodyDone(charge)
			require.Equal(t, pubsub.ValidationAccept, g.sendRaw("a peer", enc))
			continue
		}
		require.ErrorIs(t, err, errBodyTooLong)
		require.Contains(t, x.s.gaveWay.list(), b.Hash())
		require.Equal(t, pubsub.ValidationIgnore, g.sendRaw("a peer", enc))
		require.Nil(t, x.s.gossipSeals.peers[laneKey{"a peer", laneTopic}], "no place is taken")

		// By hash: the peer that announces it is left at the header, and isn't late.
		x.n.quietly(b, false)
		asked := make(chan struct{}, 10)
		pid := x.connect(func(st network.Stream) {
			var hash types.Hash
			_, _ = st.Read(hash[:])
			_, _ = st.Write(wire.Bytes())
			_, _ = st.Read(hash[:]) // until the reader ends it
			asked <- struct{}{}
		})
		f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: 10})
		x.s.askPeers(f)
		select {
		case <-asked:
		case <-time.After(3 * time.Second):
			t.Fatal("the body is read")
		}
		settle()
		require.Zero(t, f.late[pid])
		require.False(t, x.has(b))
		require.Empty(t, x.s.bodies.charges)
		require.False(t, x.s.hasBadBlock(b.Hash()))
		require.NoError(t, f.ctx.Err(), "the fetch goes on")
		f.release()

		// The block with this header at its right length is still taken.
		right := block.NewBlock(b.Header(), nil).(*block.Block)
		x.serve(right)
		x.n.certify(right)
		x.s.fetchNamed(right.Hash())
		x.wait("the named block", func() bool { return x.has(right) })
	}
}

// What a message carries beyond the encoding of a full block doesn't come in either.
func TestLongMessageGivesWay(t *testing.T) {
	a := bodyAccount{size: 6000}
	require.False(t, a.tooLongWire(7032))
	require.True(t, a.tooLongWire(7033))
}

// The bound of all encodings is on the length of the block's RLP, before snappy: every
// road takes a block of exactly maxBlockBytes, and none a block one byte longer.
func TestBlockOfMaxBlockBytes(t *testing.T) {
	const most = 67_108_864
	require.EqualValues(t, most, params.Profile1MaxBlockBytes)
	for _, size := range []int{most, most + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			fits := size == most
			road := func(t *testing.T) (*boundNet, *gossipGate, *block.Block, []byte) {
				x, g, h := gasNet(t, 1<<40) // no bound by gas below this one
				b, enc := longBlock(t, h, size)
				require.Len(t, enc, size)
				x.view(10, b)
				return x, g, b, enc
			}
			framed := func(enc []byte) []byte { return syncwire.AppendChunk(nil, 0, &[4]byte{}, enc) }

			t.Run("written", func(t *testing.T) {
				_, _, b, enc := road(t)
				_, gossip := encoder.SszNetworkEncoder{}.EncodeGossip(io.Discard, &rawSSZBytes{data: enc})
				_, chunk := encodeBlockChunkPayload(b)
				_, ranged := v11.EncodeBlockPayload(b)
				for _, err := range []error{gossip, chunk, ranged} {
					require.Equal(t, fits, err == nil, "%v", err)
				}
			})
			t.Run("topic", func(t *testing.T) {
				_, g, _, enc := road(t)
				res, err := g.s.validateBlockPubSub(context.Background(), "a peer", g.message(snappy.Encode(nil, enc)))
				if fits {
					require.NoError(t, err)
					require.Equal(t, pubsub.ValidationAccept, res)
					return
				}
				require.Equal(t, pubsub.ValidationReject, res)
				require.ErrorContains(t, err, "67108865 bytes > 67108864 bytes")
			})
			t.Run("push", func(t *testing.T) {
				x, _, b, enc := road(t)
				from, to := newFakeStreamPair(x.s.cfg.p2p.PeerID(), "leader")
				go func() {
					_, _ = from.Write(framed(enc))
					_ = from.Close()
				}()
				x.s.blockPushStreamHandler(to)
				_ = to.Close()
				if fits {
					require.Eventually(t, func() bool { return x.has(b) }, 20*time.Second, 5*time.Millisecond)
					return
				}
				settle()
				require.False(t, x.has(b))
			})
			t.Run("chunk", func(t *testing.T) {
				_, _, b, enc := road(t)
				from, to := newFakeStreamPair("a peer", "another")
				go func() {
					_, _ = from.Write(framed(enc))
					_ = from.Close()
				}()
				got, err := ReadChunkedBlock(to, newFakeP2PWithHost(t), true)
				_ = to.Close()
				if fits {
					require.NoError(t, err)
					require.Equal(t, b.Hash(), got.Hash())
				} else {
					require.ErrorContains(t, err, "message length 67108865 exceeds max chunk size 67108864")
				}
				_, err = syncwire.ReadChunk(bytes.NewReader(framed(enc)), true, encoder.MaxBlockChunkSize)
				if fits {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, syncwire.ErrTooLarge)
				}
			})
		})
	}
}

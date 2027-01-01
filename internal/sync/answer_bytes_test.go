// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"bytes"
	"context"
	"io"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/leakybucket"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	v11 "github.com/n42blockchain/N42/internal/sync/v11"
)

// answerNet serves a chain of linked blocks of 1 MiB to one peer on the three roads.
type answerNet struct {
	*rangeChainStub
	t    *testing.T
	s    *Service
	fp   *fakeP2P
	pid  peer.ID
	size uint64 // of one block
}

func (c *answerNet) GetBlockByHash(h types.Hash) (block.IBlock, error) {
	for _, b := range c.byNumber {
		if b.Hash() == h {
			return b, nil
		}
	}
	return nil, nil
}

func (c *answerNet) GetHeaderByHash(h types.Hash) (block.IHeader, error) {
	if b, _ := c.GetBlockByHash(h); b != nil {
		return b.Header(), nil
	}
	return nil, nil
}

func newAnswerNet(t *testing.T, blocks uint64) *answerNet {
	s, fp := newRangeTestService(t, blocks)
	x := &answerNet{rangeChainStub: newRangeChainStub(blocks), t: t, s: s, fp: fp, pid: "asker"}
	fp.addConnectedPeer(t, x.pid, 1)
	to, parent := types.Address{1}, types.Hash{}
	tx := transaction.NewTx(&transaction.LegacyTx{GasPrice: uint256.NewInt(1), Gas: 21000, To: &to, Value: uint256.NewInt(1), Data: bytes.Repeat([]byte{7}, 1<<20)})
	for n := uint64(1); n <= blocks; n++ {
		h := syncTSmallBlock(n).Header().(*block.Header)
		h.ParentHash = parent
		b := block.NewBlock(h, []*transaction.Transaction{tx})
		x.byNumber[n], parent = b, b.Hash()
	}
	data, err := encodeBlockChunkPayload(x.byNumber[1])
	require.NoError(t, err)
	x.size = uint64(len(data))
	s.cfg.chain = x
	s.cfg.earliestBlock = func() uint64 { return 0 }
	return x
}

// spend leaves the peer with left of its bytes, and a byte a minute.
func (c *answerNet) spend(capacity, left uint64) {
	b := leakybucket.NewCollector(1, int64(capacity), time.Minute, false)
	b.Add(c.pid.String(), int64(capacity-left))
	c.s.rateLimiter.limiterMap[answerBytesTopic] = b
}

func (c *answerNet) open(serve func(*fakeStream)) *fakeStream {
	client, server := newFakeStreamPair(c.pid, c.fp.self)
	require.NoError(c.t, server.SetProtocol(protocol.ID(p2p.RPCBodiesDataTopicV1+c.fp.Encoding().ProtocolSuffix())))
	go func() { serve(server); _ = server.Close() }()
	return client
}

func (c *answerNet) byHash(h types.Hash) *fakeStream {
	return c.open(func(st *fakeStream) { c.s.serveBlockByHash(st, h) })
}

func (c *answerNet) rangeV1() *fakeStream {
	return c.open(func(st *fakeStream) {
		_ = c.s.bodiesByRangeRPCHandler(context.Background(), rangeReq(1, uint64(len(c.byNumber)), 1), st)
	})
}

func (c *answerNet) rangeV2() (*v11.RangeV2Result, error) {
	req := syncwire.RangeRequest{Start: 1, Count: uint64(len(c.byNumber))}
	st := c.open(func(st *fakeStream) { c.s.bodiesByRangeV2Handler(context.Background(), c.pid, req.Encode(), st) })
	defer func() { _ = st.Close() }()
	return v11.ReadRangeV2(st, req, nil)
}

// readAll counts the blocks of an answer of chunks.
func (c *answerNet) readAll(st *fakeStream) (n uint64) {
	defer func() { _ = st.Close() }()
	for ; ; n++ {
		if _, err := ReadChunkedBlock(st, c.fp, n == 0); err != nil {
			return n
		}
	}
}

// One peer that asks without end gets its bytes a second and no more, whether it asks
// on one road or on all of them.
func TestAnswersKeepTheByteRate(t *testing.T) {
	roads := map[string]func(*answerNet) uint64{
		"by hash":  func(x *answerNet) uint64 { return x.readAll(x.byHash(x.byNumber[1].Hash())) },
		"range /1": func(x *answerNet) uint64 { return x.readAll(x.rangeV1()) },
		"range /2": func(x *answerNet) uint64 {
			r, err := x.rangeV2()
			if err != nil {
				return 0
			}
			return uint64(len(r.Blocks))
		},
	}
	for name, use := range map[string][]string{
		"by hash": {"by hash", "by hash", "by hash", "by hash"}, "range /1": {"range /1"}, "range /2": {"range /2"},
		"all": {"by hash", "by hash", "by hash", "by hash", "range /1", "range /2"},
	} {
		t.Run(name, func(t *testing.T) {
			x := newAnswerNet(t, 20)
			var blocks atomic.Uint64
			var wg gosync.WaitGroup
			start := time.Now()
			for _, road := range use {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for time.Since(start) < 2*time.Second {
						blocks.Add(roads[road](x))
					}
				}()
			}
			wg.Wait()
			got, rate := float64(blocks.Load()*x.size), time.Since(start).Seconds()*answerBytesPerSecond
			require.Less(t, got, rate+answerBytesPerSecond/2+float64((maxHashAnswersPerMember+2)*x.size))
			require.Greater(t, got, rate/2)
		})
	}
}

// Without half of its bytes a peer is told to come again, by another word than for a
// block that isn't here, and its request by hash holds no place meanwhile.
func TestAnswersWithoutBytesLeft(t *testing.T) {
	x := newAnswerNet(t, 5)
	x.spend(4*x.size, 2*x.size-1)
	refused := func(st *fakeStream) (byte, string) {
		defer func() { _ = st.Close() }()
		code, msg, err := ReadStatusCode(st, x.fp.Encoding())
		require.NoError(t, err)
		return code, msg
	}
	start := time.Now()
	asked := x.byHash(x.byNumber[1].Hash())
	time.Sleep(hashAnswerWait / 4)
	x.s.hashAnswers.mu.Lock()
	require.Empty(t, x.s.hashAnswers.runs)
	x.s.hashAnswers.mu.Unlock()
	code, msg := refused(x.byHash(types.Hash{1}))
	require.Equal(t, blockByHashMissCode(), code)
	require.Equal(t, "block not found", msg)
	require.Less(t, time.Since(start), hashAnswerWait)
	code, msg = refused(asked)
	require.Equal(t, responseCodeServerError, code)
	require.Equal(t, "server busy", msg)
	require.GreaterOrEqual(t, time.Since(start), hashAnswerWait)

	// The bytes may go while it waits for a place.
	y := newAnswerNet(t, 1)
	y.spend(4*y.size, 4*y.size)
	var places []*hashAnswer
	for range maxHashAnswersPerPeer {
		places = append(places, y.s.hashAnswers.enter(y.pid, false, y.s.bodies.full()))
	}
	asked = y.byHash(y.byNumber[1].Hash())
	time.Sleep(hashAnswerWait / 4)
	y.s.rateLimiter.addAnswer(y.pid, 3*y.size)
	for _, r := range places {
		y.s.hashAnswers.leave(r)
	}
	code, msg = refused(asked)
	require.Equal(t, responseCodeServerError, code)
	require.Equal(t, "server busy", msg)

	code, msg = refused(x.rangeV1())
	require.Equal(t, responseCodeServerError, code)
	require.Equal(t, "server busy", msg)
	_, err := x.rangeV2()
	var refusal *syncwire.CodeError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, syncwire.CodeRateLimited, refusal.Code)
	require.Equal(t, v11RetryAfterMs, refusal.Msg)
}

// A range ends cleanly where the bytes do, and a block larger than what is left goes
// out from a bucket that is half full.
func TestRangesEndWhereTheBytesDo(t *testing.T) {
	x := newAnswerNet(t, 5)
	x.spend(4*x.size, 4*x.size)
	st := x.rangeV1()
	var n int
	var err error
	for ; err == nil; n++ {
		_, err = ReadChunkedBlock(st, x.fp, n == 0)
	}
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 3, n-1)

	x.spend(4*x.size, 4*x.size)
	r, err := x.rangeV2()
	require.NoError(t, err)
	require.Len(t, r.Blocks, 3)
	require.Equal(t, syncwire.RangeEnd{Next: 4, ServedBytes: 3 * x.size, Reason: syncwire.ReasonRateLimited}, *r.End)

	x.spend(x.size/2, x.size/4)
	require.EqualValues(t, 1, x.readAll(x.byHash(x.byNumber[1].Hash())))
	require.Zero(t, x.s.rateLimiter.limiterMap[answerBytesTopic].Remaining(x.pid.String()))
}

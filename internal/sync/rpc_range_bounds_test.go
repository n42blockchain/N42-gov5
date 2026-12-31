// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	block "github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/leakybucket"
)

type readHookChain struct {
	*rangeChainStub
	onRead func()
}

func (c *readHookChain) GetBlockByNumber(n *uint256.Int) (block.IBlock, error) {
	c.onRead()
	return c.rangeChainStub.GetBlockByNumber(n)
}

// A range is read one block at a time, so no block is read past the byte cap,
// and it is charged before its first block goes out.
func TestRangeServerReadsAndChargesAsItSends(t *testing.T) {
	data, err := encodeBlockChunkPayload(syncTSmallBlock(1))
	require.NoError(t, err)
	old := rangeReplyByteCap
	defer func() { rangeReplyByteCap = old }()
	rangeReplyByteCap = uint64(len(data)) * 2

	svc, fp, chain := rangeServiceWithBlocks(t, 1, 3, 5, 7, 9, 11, 13, 15)
	bucket := leakybucket.NewCollector(1e-6, 4096, time.Second, false)
	svc.rateLimiter.limiterMap[p2p.RPCBodiesDataTopicV1+fp.Encoding().ProtocolSuffix()] = bucket
	charged := func() (n int64) {
		for _, c := range fp.Peers().Connected() {
			n += bucket.Count(c.String())
		}
		return n
	}
	var at []int64
	svc.cfg.chain = &readHookChain{chain, func() { at = append(at, charged()) }}
	got, err := serveRange(t, svc, fp, 1, 8, 2)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, []uint64{1, 3}, got)
	require.Equal(t, []int64{0, 8, 8}, at, "charge at each read")

	// A range of which nothing is stored costs nothing, as before.
	got, err = serveRange(t, svc, fp, 21, 8, 2)
	require.False(t, err == nil || errors.Is(err, io.EOF))
	require.Empty(t, got)
	require.EqualValues(t, 8, charged())
}

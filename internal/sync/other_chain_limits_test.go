// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
)

// On another chain a peer has a wide bound of its own on pushes and on answers by hash.
func TestBlockStreamsPerPeerOnOtherChains(t *testing.T) {
	x, _, b := otherNet(t, false)
	try := func(pid string, h func(*fakeStream)) (*fakeStream, chan struct{}) {
		from, to := newFakeStreamPair("me", "me")
		to.conn.remote = peer.ID(pid)
		done := make(chan struct{})
		go func() { defer close(done); h(to) }()
		return from, done
	}
	push := func(st *fakeStream) { x.s.blockPushStreamHandler(st) }
	for range maxOtherBlocks {
		_, ok := x.s.pushReads.enter("a peer", maxOtherBlocks)
		require.True(t, ok)
		_, ok = x.s.hashSends.enter("a peer", maxOtherBlocks)
		require.True(t, ok)
	}
	from, done := try("a peer", push)
	<-done
	_ = from.Close()
	from, done = try("another peer", push)
	go func() { _ = WriteBlockChunk(from, x.c, b) }()
	<-done
	require.True(t, x.has(b))

	hash := b.Hash()
	ask := func(pid string) (block.IBlock, error) {
		from, done := try(pid, func(st *fakeStream) { x.s.blockByHashStreamHandler(st) })
		defer func() { _ = from.Close(); <-done }()
		_, _ = from.Write(hash[:])
		return ReadChunkedBlock(from, x.s.cfg.p2p, true)
	}
	_, err := ask("a peer")
	require.ErrorContains(t, err, "too many answers")
	got, err := ask("another peer")
	require.NoError(t, err)
	require.Equal(t, hash, got.Hash())
}

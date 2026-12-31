// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

type blobChain struct {
	*rangeChainStub
	db kv.RwDB
}

func (c blobChain) DB() kv.RwDB { return c.db }

// A sidecar is kept only for a block that is here, and an answer holds as many as
// can be sent.
func TestBlobSidecarsKeptAndServed(t *testing.T) {
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	svc, fp := newBlobTestService(t)
	db := memdb.NewTestDB(t)
	svc.cfg.chain = blobChain{newRangeChainStub(100), db}
	ctx := context.Background()
	gossip := func(sc *block.BlobSidecar) {
		data, err := rawdb.EncodeBlobSidecars([]*block.BlobSidecar{sc})
		require.NoError(t, err)
		require.NoError(t, svc.blobSidecarSubscriber(ctx, &rawSSZBytes{data: data}))
	}
	stored := func(n uint64, hash types.Hash) (sidecars []*block.BlobSidecar) {
		require.NoError(t, db.View(ctx, func(tx kv.Tx) (err error) {
			sidecars, err = rawdb.ReadBlobSidecars(tx, n, hash)
			return err
		}))
		return sidecars
	}
	gossip(&block.BlobSidecar{BlockNumber: 1, BlockHash: types.Hash{1}})
	require.Empty(t, stored(1, types.Hash{1}))

	root := &sync_pb.BlobSidecarsByRootRequest{}
	for n := range uint64(3) {
		h := &block.Header{Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0)}
		require.NoError(t, db.Update(ctx, func(tx kv.RwTx) error {
			rawdb.WriteHeader(tx, h)
			return rawdb.WriteCanonicalHash(tx, h.Hash(), n)
		}))
		for i := range uint64(block.MaxBlobsPerBlock) {
			gossip(&block.BlobSidecar{Index: i, BlockNumber: n, BlockHash: h.Hash()})
			root.Identifiers = append(root.Identifiers, &sync_pb.BlobIdentifierMsg{BlockRoot: h.Hash().Bytes(), Index: i})
		}
		require.Len(t, stored(n, h.Hash()), block.MaxBlobsPerBlock)
	}
	for name, serve := range map[string]func(*fakeStream) error{
		"range": func(st *fakeStream) error {
			return svc.blobSidecarsByRangeRPCHandler(ctx, &sync_pb.BlobSidecarsByRangeRequest{Count: 3}, st)
		},
		"root": func(st *fakeStream) error { return svc.blobSidecarsByRootRPCHandler(ctx, root, st) },
	} {
		client, server := newBlobStreamPair(t, fp)
		done := make(chan error, 1)
		go func() { done <- serve(server); _ = server.Close() }()
		code, _, err := ReadStatusCode(client, fp.Encoding())
		require.NoError(t, err)
		require.Zero(t, code)
		var resp sync_pb.BlobSidecarsResponse
		require.NoError(t, fp.Encoding().DecodeWithMaxLength(client, &resp), name)
		require.NoError(t, <-done, name)
		require.Len(t, resp.Sidecars, 7, name) // of 18; 1 MiB
	}
}

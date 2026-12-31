// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build n42el

package eldevp2p

import (
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The committed batch moves the head block with the progress marker, forward
// and back; a block without a stored header leaves it where it is.
func TestCommitBatchMovesHeadBlock(t *testing.T) {
	modules.N42Init()
	db := memdb.NewTestDB(t)
	hashes := make([]types.Hash, 3)
	tx, err := db.BeginRw(t.Context())
	require.NoError(t, err)
	defer tx.Rollback()
	for n := range hashes {
		h := &block.Header{Number: uint256.NewInt(uint64(n)), Difficulty: uint256.NewInt(0)}
		rawdb.WriteHeader(tx, h)
		hashes[n] = h.Hash()
		require.NoError(t, rawdb.WriteCanonicalHash(tx, hashes[n], uint64(n)))
	}
	rawdb.WriteHeadBlockHash(tx, hashes[0])
	require.NoError(t, tx.Commit())

	for _, x := range []struct {
		to   uint64
		want types.Hash
	}{{2, hashes[2]}, {1, hashes[1]}, {9, hashes[1]}} {
		tx, err := db.BeginRw(t.Context())
		require.NoError(t, err)
		require.NoError(t, new(Downloader).commitBatch(tx, x.to))
		ro, err := db.BeginRo(t.Context())
		require.NoError(t, err)
		marker, ok := ethel.ReadHeadMarker(ro)
		require.True(t, ok)
		require.Equal(t, x.to, marker)
		require.Equal(t, x.want, rawdb.ReadHeadBlockHash(ro))
		require.Equal(t, x.want, rawdb.ReadHeadHeaderHash(ro))
		ro.Rollback()
	}
}

package internal

import (
	"context"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// buildSnapshotWindow writes what init-snapshot leaves behind: headers
// HeadersFrom..pivot (N42H extra, linked), canonical rows for them, the
// snapshot pivot record and the head markers. It returns the window headers.
func buildSnapshotWindow(t *testing.T, db kv.RwDB, pivot uint64) (rawdb.SnapshotBounds, map[uint64]*block.Header) {
	t.Helper()
	bounds := rawdb.SnapshotBoundsFor(pivot, types.Hash{0x77})
	hdrs := map[uint64]*block.Header{}
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		parent := types.Hash{0xaa, 0xbb} // unknown block below the floor
		for n := bounds.HeadersFrom; n <= pivot; n++ {
			h := &block.Header{
				ParentHash: parent,
				Number:     uint256.NewInt(n),
				Extra:      append([]byte("N42H"), make([]byte, 28)...),
			}
			rawdb.WriteHeader(tx, h)
			require.NoError(t, rawdb.WriteCanonicalHash(tx, h.Hash(), n))
			hdrs[n] = h
			parent = h.Hash()
		}
		head := hdrs[pivot].Hash()
		rawdb.WriteHeadBlockHash(tx, head)
		require.NoError(t, rawdb.WriteHeadHeaderHash(tx, head))
		return rawdb.WriteSnapshotPivot(tx, pivot, types.Hash{0x77})
	}))
	return bounds, hdrs
}

func canonRow(t *testing.T, db kv.RwDB, n uint64) types.Hash {
	t.Helper()
	var h types.Hash
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		var err error
		h, err = rawdb.ReadCanonicalHash(tx, n)
		return err
	}))
	return h
}

func TestRepairCanonicalLinkageStopsAtSnapshotHeaderFloor(t *testing.T) {
	fx := coreTNewChainFixture(t)
	bc := fx.Chain
	bounds, hdrs := buildSnapshotWindow(t, fx.DB, 1000)
	require.Greater(t, bounds.HeadersFrom, uint64(1))

	for run := 0; run < 2; run++ {
		bc.repairCanonicalLinkageOnStartup()
		require.Equal(t, types.Hash{}, canonRow(t, fx.DB, bounds.HeadersFrom-1), "row below floor written on run %d", run)
		for n := bounds.HeadersFrom; n <= 1000; n++ {
			require.Equal(t, hdrs[n].Hash(), canonRow(t, fx.DB, n))
		}
	}
}

func TestRepairCanonicalLinkageRelinksInsideSnapshotWindow(t *testing.T) {
	fx := coreTNewChainFixture(t)
	bc := fx.Chain
	bounds, hdrs := buildSnapshotWindow(t, fx.DB, 1000)

	broken := bounds.HeadersFrom + 100
	require.NoError(t, fx.DB.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteCanonicalHash(tx, types.Hash{0xde, 0xad}, broken)
	}))

	for run := 0; run < 2; run++ {
		bc.repairCanonicalLinkageOnStartup()
		require.Equal(t, hdrs[broken].Hash(), canonRow(t, fx.DB, broken), "run %d", run)
		require.Equal(t, types.Hash{}, canonRow(t, fx.DB, bounds.HeadersFrom-1))
	}
}

// The broken row is exactly the floor row HeadersFrom: it is re-linked from
// header HeadersFrom+1, and nothing below the floor is read or written.
func TestRepairCanonicalLinkageRelinksTheFloorRow(t *testing.T) {
	fx := coreTNewChainFixture(t)
	bc := fx.Chain
	bounds, hdrs := buildSnapshotWindow(t, fx.DB, 1000)
	require.NoError(t, fx.DB.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteCanonicalHash(tx, types.Hash{0xde, 0xad}, bounds.HeadersFrom)
	}))
	for run := 0; run < 2; run++ {
		bc.repairCanonicalLinkageOnStartup()
		require.Equal(t, hdrs[bounds.HeadersFrom].Hash(), canonRow(t, fx.DB, bounds.HeadersFrom), "run %d", run)
		require.Equal(t, types.Hash{}, canonRow(t, fx.DB, bounds.HeadersFrom-1), "run %d", run)
	}
}

// A malformed snapshot pivot marker does not abort the repair: the stale
// HeadHeaderHash is still healed and a broken row inside the window is
// still re-linked (the walk then runs without a floor, as before the floor
// existed, and stops at the first missing header below the window).
func TestRepairCanonicalLinkageMalformedPivotMarker(t *testing.T) {
	fx := coreTNewChainFixture(t)
	bc := fx.Chain
	bounds, hdrs := buildSnapshotWindow(t, fx.DB, 1000)
	broken := bounds.HeadersFrom + 100
	require.NoError(t, fx.DB.Update(context.Background(), func(tx kv.RwTx) error {
		if err := rawdb.WriteCanonicalHash(tx, types.Hash{0xde, 0xad}, broken); err != nil {
			return err
		}
		if err := rawdb.WriteHeadHeaderHash(tx, types.Hash{0x01}); err != nil {
			return err
		}
		return tx.Put(modules.DatabaseInfo, []byte("SnapshotPivot"), []byte{1, 2, 3})
	}))
	_, _, err := func() (rawdb.SnapshotBounds, bool, error) {
		var b rawdb.SnapshotBounds
		var ok bool
		var e error
		require.NoError(t, fx.DB.View(context.Background(), func(tx kv.Tx) error {
			b, ok, e = rawdb.ReadSnapshotBounds(tx)
			return nil
		}))
		return b, ok, e
	}()
	require.Error(t, err, "setup: the pivot marker must be malformed")

	bc.repairCanonicalLinkageOnStartup()
	var head types.Hash
	require.NoError(t, fx.DB.View(context.Background(), func(tx kv.Tx) error {
		head = rawdb.ReadHeadHeaderHash(tx)
		return nil
	}))
	require.Equal(t, hdrs[1000].Hash(), head, "HeadHeaderHash not healed")
	require.Equal(t, hdrs[broken].Hash(), canonRow(t, fx.DB, broken))
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

// While deferred catch-up history is being backfilled, historical state RPC
// returns "history not yet available" instead of a value read through an
// incomplete index; latest is unaffected; after the backfill (marker gone)
// the historical answers are back and unchanged.
func TestHistoricalStateRefusedDuringHistoryGap(t *testing.T) {
	fx := apiXBuildChainFixture(t)
	t.Cleanup(func() { fx.Chain.Close() })
	api := apiXNewAPIForFixture(fx)
	bca := NewBlockChainAPI(api)
	txa := NewTransactionAPI(api, nil)
	ctx := context.Background()
	addr := avmcommon.Address(fx.Senders[0])
	old := jsonrpc.BlockNumberOrHashWithNumber(1)
	latest := jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber)

	wantOld, err := bca.GetBalance(ctx, addr, old)
	require.NoError(t, err)
	require.NotNil(t, wantOld)
	wantLatest, err := bca.GetBalance(ctx, addr, latest)
	require.NoError(t, err)
	head := uint64(len(fx.Blocks))

	setGap := func(on bool) {
		require.NoError(t, fx.DB.Update(ctx, func(tx kv.RwTx) error {
			if on {
				return changeset.WriteHistoryLag(tx, changeset.HistoryLag{From: 1, To: head})
			}
			return changeset.DeleteHistoryLag(tx)
		}))
	}

	setGap(true)
	_, err = bca.GetBalance(ctx, addr, old)
	require.ErrorIs(t, err, changeset.ErrHistoryNotYetAvailable)
	require.Contains(t, err.Error(), "history not yet available")
	_, err = bca.GetCode(ctx, addr, old)
	require.ErrorIs(t, err, changeset.ErrHistoryNotYetAvailable)
	_, err = bca.GetStorageAt(ctx, fx.ContractAddr, "0x0", old)
	require.ErrorIs(t, err, changeset.ErrHistoryNotYetAvailable)
	_, err = txa.GetTransactionCount(ctx, addr, old)
	require.ErrorIs(t, err, changeset.ErrHistoryNotYetAvailable)
	got, err := bca.GetBalance(ctx, addr, latest)
	require.NoError(t, err, "latest must stay available")
	require.Equal(t, wantLatest, got)

	setGap(false)
	got, err = bca.GetBalance(ctx, addr, old)
	require.NoError(t, err)
	require.Equal(t, wantOld, got)
}

func TestHistoryGapRefusalBounds(t *testing.T) {
	fx := apiXBuildChainFixture(t)
	t.Cleanup(func() { fx.Chain.Close() })
	head := uint64(len(fx.Blocks))
	require.NoError(t, fx.DB.View(context.Background(), func(tx kv.Tx) error {
		require.NoError(t, historyGapRefusal(tx, 0))
		return nil
	}))
	require.NoError(t, fx.DB.Update(context.Background(), func(tx kv.RwTx) error {
		return changeset.WriteHistoryLag(tx, changeset.HistoryLag{From: 2, To: 3})
	}))
	require.NoError(t, fx.DB.View(context.Background(), func(tx kv.Tx) error {
		// Below the gap too: an as-of lookup there may need a gap block.
		require.ErrorIs(t, historyGapRefusal(tx, 0), changeset.ErrHistoryNotYetAvailable)
		require.ErrorIs(t, historyGapRefusal(tx, head-1), changeset.ErrHistoryNotYetAvailable)
		require.NoError(t, historyGapRefusal(tx, head))
		require.ErrorIs(t, plainStateGapRefusal(tx, head), changeset.ErrHistoryNotYetAvailable)
		return nil
	}))
}

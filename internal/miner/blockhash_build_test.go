// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"context"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/modules/state"
)

// TestBuildReadsUnwrittenAncestorHashes: a leader builds block 4 on its own
// blocks 2 and 3, which are sealed and not written, and a transaction stores
// BLOCKHASH(1), (2) and (3). It must get the real hashes; when an ancestor is
// in neither the store nor the own sealed blocks, the build must stop.
func TestBuildReadsUnwrittenAncestorHashes(t *testing.T) {
	f := mnTNewChainFixture(t)
	w := mnTBareWorker(t, f, nil)
	sealed := make([]*block.Header, 4) // sealed[n] is block n
	parent := f.Chain.CurrentBlock().Hash()
	for n := uint64(1); n <= 3; n++ {
		h := &block.Header{Number: uint256.NewInt(n), ParentHash: parent, Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(1), GasLimit: 30_000_000, Extra: []byte{byte(n)}}
		sealed[n], parent = h, h.Hash()
		w.sealedByHash[h.Hash()] = block.NewBlockFromStorage(h.Hash(), h, &block.Body{})
	}
	// Initcode: SSTORE(n, BLOCKHASH(n)) for n = 3, 2, 1.
	var initcode []byte
	for n := byte(3); n >= 1; n-- {
		initcode = append(initcode, 0x60, n, 0x40, 0x60, n, 0x55)
	}
	initcode = append(initcode, 0x00)
	probe := crypto.CreateAddress(f.Senders[0], 0)

	build := func() (*state.IntraBlockState, error) {
		env, err := w.prepareWork(&generateParams{timestamp: uint64(time.Now().Unix()), coinbase: f.Coinbase})
		require.NoError(t, err)
		env.header.Number, env.header.ParentHash = uint256.NewInt(4), parent
		rtx, err := f.DB.BeginRo(context.Background())
		require.NoError(t, err)
		defer rtx.Rollback()
		ibs := state.New(state.NewPlainStateReader(rtx))
		w.txsPool = &mnTStubTxsPool{pending: map[types.Address][]*transaction.Transaction{f.Senders[0]: {p1csSigned(t, f, 0, nil, 0, initcode)}}}
		err = w.fillTransactions(nil, env, ibs, func(hash types.Hash, number uint64) *block.Header { return w.ancestorHeader(rtx, hash, number) },
			nil, newBuildStallWatchdog(false, ""), nil)
		if err == nil {
			require.Len(t, env.receipts, 1)
			require.Equal(t, block.ReceiptStatusSuccessful, env.receipts[0].Status)
		}
		return ibs, err
	}

	ibs, err := build()
	require.NoError(t, err)
	for n := byte(1); n <= 3; n++ {
		var got uint256.Int
		slot := types.Hash{31: n}
		ibs.GetState(probe, &slot, &got)
		require.Equal(t, sealed[n].Hash(), types.Hash(got.Bytes32()), "BLOCKHASH(%d)", n)
	}

	delete(w.sealedByHash, sealed[2].Hash())
	_, err = build()
	require.ErrorIs(t, err, internal.ErrAncestorHashUnknown)
}

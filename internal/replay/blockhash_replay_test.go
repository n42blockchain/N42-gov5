// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"context"
	"errors"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

// failingCanonical fails every read of the canonical table.
type failingCanonical struct {
	kv.Tx
	err error
}

func (f failingCanonical) GetOne(table string, key []byte) ([]byte, error) {
	if table == modules.HeaderCanonical {
		return nil, f.err
	}
	return f.Tx.GetOne(table, key)
}

// TestReplayStopsOnUnknownBlockHash: a replayed transaction stores
// BLOCKHASH(5) in block 7. It gets the target chain's hash; a missing
// canonical row or a failed read stops the replay.
func TestReplayStopsOnUnknownBlockHash(t *testing.T) {
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	cfg := rpTChainConfig()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	// SSTORE(5, BLOCKHASH(5)) as creation code.
	txn, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID: uint256.MustFromBig(cfg.ChainID), GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2), Gas: 200_000,
		Value: uint256.NewInt(0), Data: []byte{0x60, 0x05, 0x40, 0x60, 0x05, 0x55, 0x00},
	}), transaction.NewLondonSigner(cfg.ChainID), key)
	require.NoError(t, err)
	header := &block.Header{Number: uint256.NewInt(7), GasLimit: 30_000_000, Time: 70, BaseFee: uint256.NewInt(1), Difficulty: uint256.NewInt(1)}
	want := types.Hash{0x55, 0x05}

	db := memdb.NewTestDB(t)
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		run := func(dst kv.Tx) (*state.IntraBlockState, int, error) {
			e := &EngineV2{cfg: ConfigV2{ChainConfig: cfg}, log: log2.New(), stats: &Stats{}}
			ibs := state.New(state.NewPlainStateReader(tx))
			ibs.AddBalance(sender, uint256.NewInt(1_000_000_000))
			applied, _, _, _, err := e.replayTxs(ibs, state.NewNoopWriter(), []*transaction.Transaction{txn}, types.Hash{}, header, dst)
			return ibs, len(applied), err
		}
		_, n, err := run(tx)
		require.ErrorIs(t, err, internal.ErrAncestorHashUnknown)
		require.Zero(t, n)

		readErr := errors.New("page read failed")
		_, n, err = run(failingCanonical{Tx: tx, err: readErr})
		require.ErrorIs(t, err, internal.ErrAncestorHashUnknown)
		require.ErrorIs(t, err, readErr)
		require.Zero(t, n)

		require.NoError(t, rawdb.WriteCanonicalHash(tx, want, 5))
		ibs, n, err := run(tx)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		var got uint256.Int
		slot := types.Hash{31: 5}
		ibs.GetState(crypto.CreateAddress(sender, 0), &slot, &got)
		require.Equal(t, want, types.Hash(got.Bytes32()))
		return nil
	}))
}

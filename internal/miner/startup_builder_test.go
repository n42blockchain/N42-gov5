// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

type builderFaultDB struct {
	kv.RwDB
	failed, recovered atomic.Bool
}

type builderFaultTx struct {
	kv.Tx
	db *builderFaultDB
}

func (db *builderFaultDB) View(ctx context.Context, f func(kv.Tx) error) error {
	return db.RwDB.View(ctx, func(tx kv.Tx) error { return f(builderFaultTx{tx, db}) })
}

func (tx builderFaultTx) GetOne(table string, key []byte) ([]byte, error) {
	if !tx.db.recovered.Load() && table == qmdb.MetaTable && string(key) == "nextSlot" {
		tx.db.failed.Store(true)
		return nil, errors.New("injected builder read error")
	}
	return tx.Tx.GetOne(table, key)
}

func TestBuilderLoadFailure(t *testing.T) {
	for _, stage := range []string{"preload", "start"} {
		t.Run(stage, func(t *testing.T) {
			f := mnTNewChainFixtureWithEngine(t, leadHSEngine{}, func(cfg *params.ChainConfig, _ conf.GenesisAlloc) {
				cfg.ChainID.SetUint64(7743)
				cfg.StateScheme = "qmdb"
			})
			defer f.Chain.Close()
			ctx := context.Background()
			live := commitment.NewQMDBRootComputer()
			require.NoError(t, f.DB.View(ctx, func(tx kv.Tx) error {
				live.SetCold(tx)
				defer live.SetCold(nil)
				return live.LoadFrom(tx)
			}))
			live.EnableUndoRecording()
			f.Chain.SetQMDBRootComputer(live)
			fault := &builderFaultDB{RwDB: f.DB}
			if stage == "preload" {
				f.Chain.ChainDB = fault
				require.ErrorContains(t, f.Chain.PreloadMinerTree(), "injected builder read error")
				fault.recovered.Store(true)
			} else {
				require.NoError(t, f.Chain.PreloadMinerTree())
				f.Chain.ChainDB = fault
			}
			require.NoError(t, f.Chain.Start())
			require.True(t, fault.failed.Load())
			fault.recovered.Store(true)
			w := leadWorker(t, f, &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(1000)))})
			b, err := leadBuild(t, f, w, types.Hash{})
			require.NoError(t, err)
			require.Len(t, b.Transactions(), 1)
			require.Equal(t, f.Chain.CurrentBlock().Hash(), b.ParentHash())
		})
	}
}

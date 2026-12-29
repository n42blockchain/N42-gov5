// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The sums refuse a source block whose rewards do not read.
func TestSourceRewardsRefusesUnreadRewards(t *testing.T) {
	modules.N42Init()
	previousCfg := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = previousCfg })
	dir, to := t.TempDir(), types.Address{0xe1}
	update := func(f func(kv.RwTx) error) {
		t.Helper()
		db, err := mdbx.NewMDBX(log.New()).Path(dir + "/chaindata").Label(kv.ChainDB).MapSize(1 * datasize.GB).Open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.Update(context.Background(), f); err != nil {
			t.Fatal(err)
		}
	}
	blk := block.NewBlockFromReceipt(&block.Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0)}, nil, nil, nil,
		[]*block.Reward{{Address: to, Amount: uint256.NewInt(7)}}).(*block.Block)
	update(func(tx kv.RwTx) error {
		if err := rawdb.WriteBlock(tx, blk); err != nil {
			return err
		}
		return rawdb.WriteCanonicalHash(tx, blk.Hash(), 1)
	})
	if sums, n, first, err := sourceRewards(dir, 1, nil); err != nil || n != 1 || first[to] != 1 || sums[to] == nil || sums[to].Uint64() != 7 {
		t.Fatalf("good record: %v, %d, %v", sums, n, err)
	}
	update(func(tx kv.RwTx) error {
		return tx.Put(modules.BlockRewards, modules.BlockBodyKey(1, blk.Hash()), make([]byte, 41))
	})
	if _, _, _, err := sourceRewards(dir, 1, nil); !errors.Is(err, rawdb.ErrRecordLength) || !strings.Contains(err.Error(), "source block 1") {
		t.Errorf("record of a wrong length: %v", err)
	}
}

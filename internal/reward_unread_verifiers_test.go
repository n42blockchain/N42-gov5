// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// The reward calculation does not take a block whose verifiers cannot be read
// for one without verifiers, also when an ordinary reader had the block before
// it; once the record reads again the calculation goes on.
func TestRewardSeesUnreadVerifiers(t *testing.T) {
	bc, child := internal.NewRewardTestChain(t)
	good := bc.ChainDB
	conf := &params.ChainConfig{
		BeijingBlock: big.NewInt(0),
		Apos:         &params.APosConfig{RewardEpoch: 1, RewardLimit: big.NewInt(100)},
	}
	reward := func() (err error) {
		if verr := good.View(context.Background(), func(tx kv.Tx) error {
			ibs := state.New(state.NewPlainStateReader(tx))
			_, _, err = apos.DoReward(conf, ibs, &block.Header{Number: uint256.NewInt(2)}, bc)
			return nil
		}); verr != nil {
			t.Fatal(verr)
		}
		return err
	}
	readable := func() {
		t.Helper()
		if blk := bc.GetBlock(child.Hash(), 1); blk == nil || blk.Hash() != child.Hash() {
			t.Fatal("the ordinary reader lost the block")
		}
	}
	key := modules.BlockBodyKey(1, child.Hash())
	put := func(v []byte) {
		t.Helper()
		if err := good.Update(context.Background(), func(tx kv.RwTx) error {
			return tx.Put(modules.BlockVerify, key, v)
		}); err != nil {
			t.Fatal(err)
		}
	}

	bc.ChainDB = internal.BreakTestTable(good, modules.BlockVerify)
	readable()
	if err := reward(); !consensus.IsInternalError(err) || !errors.Is(err, internal.ErrTestDisk) {
		t.Errorf("failed read: %v", err)
	}
	bc.ChainDB = good
	if err := reward(); err != nil {
		t.Errorf("no verifiers stored: %v", err)
	}

	internal.ForgetTestBlock(bc, child.Hash())
	put(make([]byte, 41))
	readable()
	if err := reward(); !consensus.IsInternalError(err) {
		t.Errorf("record of another length: %v", err)
	}

	if err := good.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteVerifies(tx, child.Hash(), 1, []*block.Verify{{Address: types.Address{1}}})
	}); err != nil {
		t.Fatal(err)
	}
	if err := reward(); err != nil {
		t.Errorf("good record: %v", err)
	}
}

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
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// rewardPerBlock is what a 50 N deposit earns a block: 0.375 N a month of 30
// days with 500 blocks each.
const rewardPerBlock = 25_000_000_000_000

// Every block pays the rewards of the block before it.
var everyBlockRewards = &params.ChainConfig{
	BeijingBlock: big.NewInt(0),
	Apos:         &params.APosConfig{RewardEpoch: 1, RewardLimit: big.NewInt(1)},
}

func updateDB(t *testing.T, db kv.RwDB, f func(kv.RwTx) error) {
	t.Helper()
	if err := db.Update(context.Background(), f); err != nil {
		t.Fatal(err)
	}
}

// putDeposit stores a 50 N deposit of addr.
func putDeposit(t *testing.T, db kv.RwDB, addr types.Address) {
	t.Helper()
	sk, err := bls.RandKey()
	if err != nil {
		t.Fatal(err)
	}
	amount := new(uint256.Int).Mul(uint256.NewInt(50), uint256.NewInt(params.N))
	updateDB(t, db, func(tx kv.RwTx) error {
		return rawdb.PutDeposit(tx, addr, types.PublicKey(sk.PublicKey().Marshal()), *amount)
	})
}

func putVerifier(t *testing.T, db kv.RwDB, blk block.IBlock, addr types.Address) {
	t.Helper()
	updateDB(t, db, func(tx kv.RwTx) error {
		return rawdb.WriteVerifies(tx, blk.Hash(), blk.Number64().Uint64(), []*block.Verify{{Address: addr}})
	})
}

// damageRecord cuts the verifiers record of blk or the deposit of addr to a
// length that no version writes.
func damageRecord(t *testing.T, db kv.RwDB, table string, blk block.IBlock, addr types.Address) {
	t.Helper()
	key := addr[:]
	if table == modules.BlockVerify {
		key = modules.BlockBodyKey(blk.Number64().Uint64(), blk.Hash())
	}
	updateDB(t, db, func(tx kv.RwTx) error { return tx.Put(table, key, make([]byte, 41)) })
}

// The reward calculation does not take a record that cannot be read for an
// absent one, also when an ordinary reader had the block before it; once the
// record reads again the reward is paid.
func TestRewardSeesUnreadVerifiers(t *testing.T) {
	bc, child := internal.NewRewardTestChain(t)
	good, addr := bc.ChainDB, types.Address{1}
	reward := func() (rewards []*block.Reward, err error) {
		t.Helper()
		if blk := bc.GetBlock(child.Hash(), 1); blk == nil || blk.Hash() != child.Hash() {
			t.Fatal("the ordinary reader lost the block")
		}
		if verr := good.View(context.Background(), func(tx kv.Tx) error {
			ibs := state.New(state.NewPlainStateReader(tx))
			rewards, _, err = apos.DoReward(everyBlockRewards, ibs, &block.Header{Number: uint256.NewInt(2)}, bc)
			return nil
		}); verr != nil {
			t.Fatal(verr)
		}
		return rewards, err
	}
	requireNone := func(name string) {
		t.Helper()
		if rewards, err := reward(); err != nil || len(rewards) != 0 {
			t.Errorf("%s: %v, %v", name, rewards, err)
		}
	}
	requirePaid := func(name string) {
		t.Helper()
		rewards, err := reward()
		if err != nil || len(rewards) != 1 || rewards[0].Address != addr || !rewards[0].Amount.Eq(uint256.NewInt(rewardPerBlock)) {
			t.Errorf("%s: %v, %v", name, rewards, err)
		}
	}
	requireInternal := func(name string, cause error) {
		t.Helper()
		if rewards, err := reward(); !consensus.IsInternalError(err) || cause != nil && !errors.Is(err, cause) {
			t.Errorf("%s: %v, %v", name, rewards, err)
		}
	}

	bc.ChainDB = internal.BreakTestTable(good, modules.BlockVerify)
	requireInternal("failed read of the verifiers", internal.ErrTestDisk)
	bc.ChainDB = good
	requireNone("no verifiers stored")

	internal.ForgetTestBlock(bc, child.Hash())
	putVerifier(t, good, child, addr)
	requireNone("no deposit stored")
	putDeposit(t, good, addr)
	requirePaid("good records")

	damageRecord(t, good, modules.Deposit, child, addr)
	requireInternal("damaged deposit", nil)
	putDeposit(t, good, addr)
	requirePaid("deposit good again")

	internal.ForgetTestBlock(bc, child.Hash())
	damageRecord(t, good, modules.BlockVerify, child, addr)
	requireInternal("damaged verifiers", rawdb.ErrRecordLength)
	putVerifier(t, good, child, addr)
	requirePaid("verifiers good again")
}

// A block whose reward needs a damaged record is not imported and not marked
// bad; the same block is imported, with its reward, once the record reads again.
func TestImportWaitsForADamagedRewardRecord(t *testing.T) {
	addr := types.Address{0xd1}
	for _, table := range []string{modules.BlockVerify, modules.Deposit} {
		t.Run(table, func(t *testing.T) {
			bc := internal.NewRewardImportChain(t, func(chain consensus.N42ChainHeaderReader, ibs *state.IntraBlockState, h *block.Header) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
				return apos.DoReward(everyBlockRewards, ibs, h, chain)
			})
			db, parent := bc.ChainDB, bc.CurrentBlock()
			balance := func() *uint256.Int {
				t.Helper()
				var got *uint256.Int
				if err := db.View(context.Background(), func(tx kv.Tx) error {
					got = state.New(state.NewPlainStateReader(tx)).GetBalance(addr).Clone()
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return got
			}
			// The state root of the block that pays the reward and does no more.
			ph := parent.Header().(*block.Header)
			h := &block.Header{ParentHash: parent.Hash(), Number: uint256.NewInt(ph.Number.Uint64() + 1), GasLimit: ph.GasLimit,
				Time: ph.Time + 10, Coinbase: ph.Coinbase, BaseFee: uint256.NewInt(1), Difficulty: uint256.NewInt(1)}
			if err := db.View(context.Background(), func(tx kv.Tx) error {
				ibs := state.New(state.NewPlainStateReader(tx))
				ibs.CreateAccount(addr, false)
				ibs.AddBalance(addr, uint256.NewInt(rewardPerBlock))
				h.Root = ibs.IntermediateRoot()
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			blk := block.NewBlockFromReceipt(h, nil, nil, nil, nil)

			putVerifier(t, db, parent, addr)
			putDeposit(t, db, addr)
			damageRecord(t, db, table, parent, addr)
			internal.ForgetTestBlock(bc, parent.Hash())
			for try := 1; try <= 2; try++ {
				if _, err := bc.InsertChain([]block.IBlock{blk}); !consensus.IsInternalError(err) || errors.Is(err, consensus.ErrExecutionInvalid) {
					t.Errorf("try %d on the damaged record: %v", try, err)
				}
				if bc.BadSibling(blk.Hash()) {
					t.Error("the block is marked bad")
				}
				if got := bc.CurrentBlock().Hash(); got != parent.Hash() || !balance().IsZero() {
					t.Errorf("try %d changed the chain: head %x, balance %s", try, got, balance().Dec())
				}
			}
			putVerifier(t, db, parent, addr)
			putDeposit(t, db, addr)
			if _, err := bc.InsertChain([]block.IBlock{blk}); err != nil {
				t.Fatalf("import on the good record: %v", err)
			}
			if got := bc.CurrentBlock().Hash(); got != blk.Hash() || !balance().Eq(uint256.NewInt(rewardPerBlock)) {
				t.Errorf("head %x, balance %s", got, balance().Dec())
			}
		})
	}
}

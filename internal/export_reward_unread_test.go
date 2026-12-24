// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/state"
)

// ErrTestDisk is the error of the reads that BreakTestTable makes fail.
var ErrTestDisk = errDisk

// NewRewardTestChain returns a chain of a genesis and one block.
func NewRewardTestChain(t *testing.T) (*BlockChain, *block.Block) {
	bc, _, child := newReaderTestChain(t)
	return bc, child
}

// BreakTestTable returns db with every read of table failing.
func BreakTestTable(db kv.RwDB, table string) kv.RwDB {
	return &brokenViewDB{brokenDB{db, table}}
}

// ForgetTestBlock drops a block from the block cache.
func ForgetTestBlock(bc *BlockChain, hash types.Hash) { bc.blockCache.Remove(hash) }

// RewardFunc computes and pays the rewards of a block.
type RewardFunc func(consensus.N42ChainHeaderReader, *state.IntraBlockState, *block.Header) ([]*block.Reward, map[types.Address]*uint256.Int, error)

type rewardFuncEngine struct {
	coreTFakerEngine
	reward RewardFunc
}

func (e rewardFuncEngine) Finalize(chain consensus.ChainHeaderReader, header block.IHeader, ibs *state.IntraBlockState, _ []*transaction.Transaction, _ []block.IHeader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
	return e.reward(chain.(consensus.N42ChainHeaderReader), ibs, header.(*block.Header))
}

// NewRewardImportChain returns an executed chain that pays reward on import.
func NewRewardImportChain(t *testing.T, reward RewardFunc) *BlockChain {
	f := coreTNewChainFixture(t)
	f.Chain.process = NewStateProcessor(f.Config, f.Chain, rewardFuncEngine{reward: reward})
	return f.Chain
}

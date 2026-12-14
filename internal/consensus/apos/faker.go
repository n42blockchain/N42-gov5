// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.
//
// Faker is a testing consensus engine that accepts all blocks as valid.
// Implements consensus.Engine so unit tests can bypass real validation
// and still exercise the block production pipeline. sealMu serialises
// Seal calls and lastSealedNum prevents duplicate blocks at the same
// height, which is critical for deterministic test runs.

package apos

import (
	"errors"
	"sync"
	"time"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// Faker is a testing consensus engine that accepts all blocks as valid.
// It is useful for testing purposes where consensus validation should be bypassed.
type Faker struct {
	parisDev      bool
	sealMu        sync.Mutex // Prevent concurrent sealing
	lastSealedNum uint64     // Last sealed block number (prevent duplicate blocks)
}

// NewParisDevFaker seals the native body commitments in the isolated Paris profile.
func NewParisDevFaker() consensus.Engine { return &Faker{parisDev: true} }

// NewFaker creates a new Faker consensus engine.
func NewFaker() consensus.Engine {
	return &Faker{}
}

func (f *Faker) Author(header block.IHeader) (types.Address, error) {
	h, ok := header.(*block.Header)
	if !ok {
		return types.Address{}, errors.New("invalid header type: expected *block.Header")
	}
	return h.Coinbase, nil
}

func (f *Faker) VerifyHeader(chain consensus.ChainHeaderReader, header block.IHeader, seal bool) error {
	// Faker accepts all headers as valid
	return nil
}

func (f *Faker) VerifyHeaders(chain consensus.ChainHeaderReader, headers []block.IHeader, seals []bool) (chan<- struct{}, <-chan error) {
	abort := make(chan struct{})
	results := make(chan error, len(headers))
	go func() {
		for range headers {
			select {
			case <-abort:
				return
			case results <- nil:
			}
		}
	}()
	return abort, results
}

func (f *Faker) VerifyUncles(chain consensus.ConsensusChainReader, blk block.IBlock) error {
	// Faker accepts all uncles as valid
	return nil
}

func (f *Faker) Prepare(chain consensus.ChainHeaderReader, header block.IHeader) error {
	// Set difficulty for the block (required for ReorgNeeded to work correctly)
	h, ok := header.(*block.Header)
	if !ok {
		return errors.New("invalid header type: expected *block.Header")
	}
	parent, _ := chain.GetHeaderByHash(h.ParentHash)
	if parent != nil {
		h.Difficulty = f.CalcDifficulty(chain, h.Time, parent)
	} else {
		h.Difficulty = uint256.NewInt(1)
	}
	return nil
}

func (f *Faker) Finalize(chain consensus.ChainHeaderReader, header block.IHeader, ibs *state.IntraBlockState, txs []*transaction.Transaction, uncles []block.IHeader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
	// Faker does not issue rewards
	return nil, nil, nil
}

func (f *Faker) FinalizeAndAssemble(chain consensus.ChainHeaderReader, header block.IHeader, ibs *state.IntraBlockState, txs []*transaction.Transaction, uncles []block.IHeader, receipts []*block.Receipt) (block.IBlock, []*block.Reward, map[types.Address]*uint256.Int, error) {
	if f.parisDev {
		h := block.CopyHeader(header.(*block.Header))
		h.ResetHashCache()
		h.Bloom = block.CreateBloom(receipts)
		h.TxHash = block.TxRootAt(txs, h.Time)
		h.ReceiptHash = block.EthereumReceiptRoot(receipts, true)
		return block.NewBlock(h, txs), nil, nil, nil
	}
	return block.NewBlock(header, txs), nil, nil, nil
}

func (f *Faker) Rewards(tx kv.RwTx, header block.IHeader, ibs *state.IntraBlockState, setRewards bool) ([]*block.Reward, error) {
	// Faker does not issue rewards
	return nil, nil
}

func (f *Faker) Seal(chain consensus.ChainHeaderReader, blk block.IBlock, results chan<- block.IBlock, stop <-chan struct{}) error {
	// Prevent concurrent sealing - only one block at a time
	f.sealMu.Lock()
	defer f.sealMu.Unlock()

	blockNumber, err := requireBlockNumber(blk, "block number unavailable")
	if err != nil {
		return err
	}
	blockNum := blockNumber.Uint64()

	// Skip if we've already sealed this block number (prevent duplicate blocks)
	if blockNum <= f.lastSealedNum && f.lastSealedNum > 0 {
		return nil
	}

	// 2 second block time for dev mode
	delay := time.NewTimer(2 * time.Second)
	defer delay.Stop()

	select {
	case <-delay.C:
		if blockNum <= f.lastSealedNum && f.lastSealedNum > 0 {
			return nil
		}
		f.lastSealedNum = blockNum
		select {
		case results <- blk:
		case <-stop:
		}
	case <-stop:
		return nil
	}
	return nil
}

func (f *Faker) SealHash(header block.IHeader) types.Hash {
	return header.Hash()
}

func (f *Faker) CalcDifficulty(chain consensus.ChainHeaderReader, time uint64, parent block.IHeader) *uint256.Int {
	// Return difficulty = parent.Number + 2 to ensure TD always increases
	// This guarantees ReorgNeeded returns true for new blocks
	parentNumber, err := requireHeaderNumber(parent, "parent header number unavailable")
	if err != nil {
		return uint256.NewInt(0)
	}
	return uint256.NewInt(0).Add(parentNumber, uint256.NewInt(2))
}

func (f *Faker) Type() params.ConsensusType {
	return params.Faker
}

func (f *Faker) APIs(chain consensus.ConsensusChainReader) []jsonrpc.API {
	return nil
}

func (f *Faker) Close() error {
	return nil
}

func (f *Faker) IsServiceTransaction(sender types.Address, syscall consensus.SystemCall) bool {
	return false
}

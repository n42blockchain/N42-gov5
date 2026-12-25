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
// EVM context adapters. Builds vm.BlockContext and vm.TxContext
// snapshots from a BlockChain + header pair so the EVM sees a
// consistent view of block number, base fee, coinbase and
// difficulty, honouring EIP-1559 and EIP-3198 rules.

package internal

import (
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/params"
)

// NewEVMBlockContext creates a new context for use in the EVM.
func NewEVMBlockContext(header *block.Header, blockHashFunc func(n uint64) types.Hash, engine consensus.Engine, chainCfg *params.ChainConfig, author *types.Address) evmtypes.BlockContext {
	// If we don't have an explicit author (i.e. not mining), extract from the header
	var beneficiary types.Address
	if author == nil {
		if engine != nil {
			beneficiary, _ = engine.Author(header) // Ignore error, we're past header validation
		}
		if beneficiary == (types.Address{}) {
			beneficiary = header.Coinbase
		}
	} else {
		beneficiary = *author
	}
	var baseFee uint256.Int
	if header.BaseFee != nil {
		baseFee.SetFromBig(header.BaseFee.ToBig())
	}
	excessBlobGas := uint64(0)
	if header.ExcessBlobGas != nil {
		excessBlobGas = *header.ExcessBlobGas
	}
	blobBaseFee := transaction.CalcBlobFee(excessBlobGas)
	if chainCfg != nil {
		blobBaseFee = chainCfg.CalcBlobFee(excessBlobGas, header.Time)
	}
	difficulty := new(big.Int)
	if header.Difficulty != nil {
		difficulty = header.Difficulty.ToBig()
	}

	var prevRandDao *types.Hash
	if header.Difficulty != nil && header.Difficulty.Cmp(uint256.NewInt(0)) == 0 {
		// EIP-4399. We use SerenityDifficulty (i.e. 0) as a telltale of Proof-of-Stake blocks.
		prevRandDao = &header.MixDigest
	}

	consensusType := params.ConsensusType("")
	if engine != nil {
		consensusType = engine.Type()
	}
	policy := newExecutionChainPolicy(nil, consensusType)
	headerNumber := uint64(0)
	if number, err := requireHeaderNumber(header, "header number unavailable"); err == nil {
		headerNumber = number.Uint64()
	}

	// EIP-7843: SLOTNUM reads the header's slot number on Amsterdam blocks.
	var slot uint64
	if header.SlotNumber != nil && chainCfg != nil && chainCfg.IsGlamsterdam(header.Time) {
		slot = *header.SlotNumber
	}

	return evmtypes.BlockContext{
		CanTransfer:   CanTransfer,
		Transfer:      policy.transferFunc(),
		GetHash:       blockHashFunc,
		Coinbase:      beneficiary,
		BlockNumber:   headerNumber,
		Time:          header.Time,
		Difficulty:    difficulty,
		BaseFee:       &baseFee,
		BlobBaseFee:   blobBaseFee,
		ExcessBlobGas: excessBlobGas,
		GasLimit:      header.GasLimit,
		PrevRanDao:    prevRandDao,
		Slot:          slot,
	}
}

// NewCheckedEVMBlockContext is NewEVMBlockContext for a caller that executes
// single messages through ApplyMessage: a message that asks for an unknown
// ancestor hash fails with ErrAncestorHashUnknown.
func NewCheckedEVMBlockContext(header *block.Header, getHeader func(hash types.Hash, number uint64) *block.Header, engine consensus.Engine, chainCfg *params.ChainConfig) evmtypes.BlockContext {
	hashes := NewBlockHashes(header, getHeader)
	ctx := NewEVMBlockContext(header, hashes.Get, engine, chainCfg, nil)
	ctx.HashErr = hashes.Err
	return ctx
}

// NewEVMTxContext creates a new transaction context for a single transaction.
func NewEVMTxContext(msg Message) evmtypes.TxContext {
	var gasPrice *uint256.Int
	if direct, ok := msg.(directExecutionValues); ok {
		gasPrice, _, _, _ = direct.ExecutionValues()
	} else {
		gasPrice = msg.GasPrice()
	}
	return evmtypes.TxContext{
		Origin:     msg.From(),
		GasPrice:   gasPrice,
		BlobHashes: append([]types.Hash(nil), msg.BlobHashes()...),
	}
}

// blockHashWindow is how many ancestors BLOCKHASH can name.
const blockHashWindow = 256

// ErrAncestorHashUnknown reports a BLOCKHASH inside the window whose header
// this node could not find. It is a fault of the node, not of the block: the
// execution that asked for it has no valid result, whatever it returned.
var ErrAncestorHashUnknown = errors.New("hash of an ancestor inside the BLOCKHASH window is unknown")

// BlockHashes answers BLOCKHASH for one block by walking the parent hashes
// back from its header. The EVM's callback has no error result, so a hash that
// is inside the window and cannot be found reads as zero and is recorded:
// whoever ran the EVM must check Err before it uses the result. It is safe for
// concurrent use, and calls getHeader from one goroutine at a time.
type BlockHashes struct {
	ref       *block.Header
	getHeader func(hash types.Hash, number uint64) *block.Header

	mu     sync.Mutex
	hashes []types.Hash // hashes[i] is the hash of block ref-1-i
	err    error
}

// NewBlockHashes returns the BLOCKHASH source of the block ref. getHeader must
// find every ancestor of ref inside the window, stored or not; nil knows only
// the parent.
func NewBlockHashes(ref *block.Header, getHeader func(hash types.Hash, number uint64) *block.Header) *BlockHashes {
	return &BlockHashes{ref: ref, getHeader: getHeader}
}

// Err returns the first hash that could not be found, wrapped in
// ErrAncestorHashUnknown, or nil.
func (b *BlockHashes) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

// Get returns the hash of block n: zero outside the window, and zero with Err
// set when it is inside and unknown.
func (b *BlockHashes) Get(n uint64) types.Hash {
	b.mu.Lock()
	defer b.mu.Unlock()
	refNumber, err := requireHeaderNumber(b.ref, "")
	if err != nil {
		return b.fail(n, "the executed header has no number")
	}
	num := refNumber.Uint64()
	if n >= num || num-n > blockHashWindow {
		return types.Hash{}
	}
	if len(b.hashes) == 0 {
		b.hashes = append(b.hashes, b.ref.ParentHash)
	}
	idx := num - n - 1
	for uint64(len(b.hashes)) <= idx {
		if b.getHeader == nil {
			return b.fail(n, "no header source")
		}
		hash, number := b.hashes[len(b.hashes)-1], num-uint64(len(b.hashes))
		header := b.getHeader(hash, number)
		if header == nil {
			return b.fail(n, fmt.Sprintf("header %d (%x) not found", number, hash[:8]))
		}
		if got, err := requireHeaderNumber(header, ""); err != nil || got.Uint64() != number {
			return b.fail(n, fmt.Sprintf("header found for %d (%x) does not carry that number", number, hash[:8]))
		}
		b.hashes = append(b.hashes, header.ParentHash)
	}
	return b.hashes[idx]
}

func (b *BlockHashes) fail(n uint64, why string) types.Hash {
	if b.err == nil {
		b.err = fmt.Errorf("%w: BLOCKHASH(%d): %s", ErrAncestorHashUnknown, n, why)
	}
	return types.Hash{}
}

// ancestorHashReports holds the last report of each step.
var ancestorHashReports struct {
	sync.Mutex
	last map[string]ancestorHashReport
}

type ancestorHashReport struct {
	what string
	at   time.Time
}

// ReportAncestorHashUnknown logs that step (import, build) stopped on err, an
// ErrAncestorHashUnknown, which names the block, the missing height and the
// start of its hash. A block is tried again and again, so the same error is
// logged once a minute; the result says whether it was logged.
func ReportAncestorHashUnknown(step string, err error) bool {
	r, now := &ancestorHashReports, time.Now()
	r.Lock()
	last := r.last[step]
	if last.what == err.Error() && now.Sub(last.at) < time.Minute {
		r.Unlock()
		return false
	}
	if r.last == nil {
		r.last = map[string]ancestorHashReport{}
	}
	r.last[step] = ancestorHashReport{err.Error(), now}
	r.Unlock()
	log.Error("this node cannot read an ancestor's header and cannot execute the block",
		"step", step, "err", err,
		"wayOut", "no verdict on the block. If this repeats after a restart, the header is lost and the data directory must be rebuilt from a bundle or a healthy copy. "+
			"On a validator ask the coordinator of the network first: the vote record is inside this data directory, also with a separate vote store (hotstuff-votes), and rebuilding loses it. "+
			"The key then needs a vote floor above every view it signed (docs/CHAIN94_OPERATOR_HANDOFF.md, \"A floor for a lost record\"), and no second member may be rebuilt at the same time")
	return true
}

// GetHashFn is NewBlockHashes(ref, getHeader).Get, for callers that cannot act
// on an unknown hash. An execution whose result is used must take BlockHashes
// and check Err.
func GetHashFn(ref *block.Header, getHeader func(hash types.Hash, number uint64) *block.Header) func(n uint64) types.Hash {
	return NewBlockHashes(ref, getHeader).Get
}

// CanTransfer checks whether there are enough funds in the address' account to make a transfer.
// This does not take the necessary gas in to account to make the transfer valid.
func CanTransfer(db evmtypes.IntraBlockState, addr types.Address, amount *uint256.Int) bool {
	return !db.GetBalance(addr).Lt(amount)
}

// Transfer subtracts amount from sender and adds amount to recipient using the given Db
func Transfer(db evmtypes.IntraBlockState, sender, recipient types.Address, amount *uint256.Int, bailout bool) {
	if !bailout {
		db.SubBalance(sender, amount)
	}
	db.AddBalance(recipient, amount)
}

// BorTransfer transfer in Bor
func BorTransfer(db evmtypes.IntraBlockState, sender, recipient types.Address, amount *uint256.Int, bailout bool) {
	// get inputs before
	//input1 := db.GetBalance(sender).Clone()
	//input2 := db.GetBalance(recipient).Clone()

	if !bailout {
		db.SubBalance(sender, amount)
	}
	db.AddBalance(recipient, amount)

	//// get outputs after
	//output1 := db.GetBalance(sender).Clone()
	//output2 := db.GetBalance(recipient).Clone()
	//
	//// add transfer log
	//AddTransferLog(db, sender, recipient, amount, input1, input2, output1, output2)
}

// ChainContext supports retrieving headers and consensus parameters from the
// current blockchain to be used during transaction processing.
type ChainContext interface {
	// Engine retrieves the chain's consensus engine.
	Engine() consensus.Engine

	// GetHeader returns the header corresponding to the hash/number argument pair.
	GetHeader(types.Hash, uint64) *block.Header
}

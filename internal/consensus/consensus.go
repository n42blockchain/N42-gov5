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
// Consensus engine interfaces and chain readers.
// Defines SystemCall, the system contract invocation callback, and
// ChainHeaderReader, the minimal chain access surface required for
// header verification. Callers use this interface to fetch the chain
// config, current block and historical headers by hash or number.

package consensus

import (
	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

type SystemCall func(contract types.Address, data []byte) ([]byte, error)

// ChainHeaderReader defines a small collection of methods needed to access the local
// blockchain during header verification.
//
// Note on signature consistency (tech debt):
// - GetHeaderByNumber/GetHeader return nil on error (no error return)
// - GetHeaderByHash/GetBlockByNumber return (nil, error)
// This inconsistency should be unified in a future refactoring.
type ChainHeaderReader interface {
	// Config retrieves the blockchain's chain configuration.
	Config() *params.ChainConfig

	// CurrentBlock retrieves the current block from the local chain.
	CurrentBlock() block.IBlock

	// GetHeader retrieves a block header from the database by hash and number.
	// Returns nil if not found or on error.
	GetHeader(hash types.Hash, number *uint256.Int) block.IHeader

	// GetHeaderByNumber retrieves a block header from the database by number.
	// Returns nil if not found or on error.
	GetHeaderByNumber(number *uint256.Int) block.IHeader

	// GetHeaderByHash retrieves a block header from the database by its hash.
	GetHeaderByHash(hash types.Hash) (block.IHeader, error)

	// GetTd retrieves the total difficulty from the database by hash and number.
	// Returns nil if not found.
	GetTd(types.Hash, *uint256.Int) *uint256.Int

	// GetBlockByNumber retrieves a block from the database by number.
	GetBlockByNumber(number *uint256.Int) (block.IBlock, error)
}

// N42ChainHeaderReader extends the generic consensus reader with N42-specific
// reward and deposit accessors. It should be used only by N42 consensus and
// reward paths, not by generic ETH EL execution code.
type N42ChainHeaderReader interface {
	ChainHeaderReader

	// GetDepositInfo retrieves the reward per block and the most per epoch of
	// an address, both nil without a deposit. An error is a failed local read.
	GetDepositInfo(address types.Address) (perBlock, perEpoch *uint256.Int, err error)

	// GetAccountRewardUnpaid retrieves unpaid reward for an account.
	GetAccountRewardUnpaid(account types.Address) (*uint256.Int, error)
}

// ConsensusChainReader defines methods needed to access the local blockchain
// during header and/or uncle verification by the consensus engine.
// Note: This is different from N42.ChainReader which is the external API interface.
type ConsensusChainReader interface {
	ChainHeaderReader

	// GetBlock retrieves a block from the database by hash and number.
	GetBlock(hash types.Hash, number uint64) block.IBlock
}

// Engine is an algorithm agnostic consensus engine.
type Engine interface {
	EngineReader

	// VerifyHeader checks whether a header conforms to the consensus rules of a
	// given engine. Verifying the seal may be done optionally here, or explicitly
	// via the VerifySeal method.
	VerifyHeader(chain ChainHeaderReader, header block.IHeader, seal bool) error

	// VerifyHeaders is similar to VerifyHeader, but verifies a batch of headers
	// concurrently. The method returns a quit channel to abort the operations and
	// a results channel to retrieve the async verifications (the order is that of
	// the input slice).
	VerifyHeaders(chain ChainHeaderReader, headers []block.IHeader, seals []bool) (chan<- struct{}, <-chan error)

	// VerifyUncles verifies that the given block's uncles conform to the consensus
	// rules of a given engine.
	VerifyUncles(chain ConsensusChainReader, block block.IBlock) error

	// Prepare initializes the consensus fields of a block header according to the
	// rules of a particular engine. The changes are executed inline.
	Prepare(chain ChainHeaderReader, header block.IHeader) error

	// Finalize runs any post-transaction state modifications (e.g. block rewards)
	// but does not assemble the block.
	//
	// Note: The block header and state database might be updated to reflect any
	// consensus rules that happen at finalization (e.g. block rewards).
	Finalize(chain ChainHeaderReader, header block.IHeader, state *state.IntraBlockState, txs []*transaction.Transaction,
		uncles []block.IHeader) ([]*block.Reward, map[types.Address]*uint256.Int, error)

	// FinalizeAndAssemble runs any post-transaction state modifications (e.g. block
	// rewards) and assembles the final block.
	//
	// Note: The block header and state database might be updated to reflect any
	// consensus rules that happen at finalization (e.g. block rewards).
	FinalizeAndAssemble(chain ChainHeaderReader, header block.IHeader, state *state.IntraBlockState, txs []*transaction.Transaction,
		uncles []block.IHeader, receipts []*block.Receipt) (block.IBlock, []*block.Reward, map[types.Address]*uint256.Int, error)

	// Seal generates a new sealing request for the given input block and pushes
	// the result into the given channel.
	//
	// Note, the method returns immediately and will send the result async. More
	// than one result may also be returned depending on the consensus algorithm.
	Seal(chain ChainHeaderReader, block block.IBlock, results chan<- block.IBlock, stop <-chan struct{}) error

	// SealHash returns the hash of a block prior to it being sealed.
	SealHash(header block.IHeader) types.Hash

	// CalcDifficulty is the difficulty adjustment algorithm. It returns the difficulty
	// that a new block should have.
	CalcDifficulty(chain ChainHeaderReader, time uint64, parent block.IHeader) *uint256.Int

	// APIs returns the RPC APIs this consensus engine provides.
	APIs(chain ConsensusChainReader) []jsonrpc.API

	// Close terminates any background threads maintained by the consensus engine.
	Close() error
}

// EngineReader defines the read-only methods of the consensus engine.
// All implementations must be thread-safe.
type EngineReader interface {
	// Author retrieves the Ethereum address of the account that minted the given
	// block, which may be different from the header's coinbase if a consensus
	// engine is based on signatures.
	Author(header block.IHeader) (types.Address, error)

	// IsServiceTransaction returns true if the sender is a service transaction
	// (free, no baseFee after EIP-1559).
	IsServiceTransaction(sender types.Address, syscall SystemCall) bool

	// Type returns the consensus engine type.
	Type() params.ConsensusType
}

// SystemAddress is the reserved system contract address used for consensus operations.
var SystemAddress = types.HexToAddress("0xffffFFFfFFffffffffffffffFfFFFfffFFFfFFfE")

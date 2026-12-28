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
// Sentinel errors returned by the core chain machinery:
// ErrKnownBlock, ErrFutureBlock, ErrPrunedAncestor, ErrNonceTooLow
// and friends. Callers (miner, sync, RPC) use these for branching
// logic without string-matching.

package internal

import (
	"errors"

	"github.com/n42blockchain/N42/common"
)

var (
	ErrInvalidBlock  = errors.New("invalid block")
	ErrInvalidPubSub = errors.New("PubSub is nil")
)

var (

	// ErrBannedHash is returned if a block to import is on the banned list.
	ErrBannedHash = errors.New("banned hash")

	// ErrNoGenesis is returned when there is no Genesis Block.
	ErrNoGenesis = errors.New("genesis not found in chain")

	errSideChainReceipts = errors.New("side blocks can't be accepted as ancient chain data")
)

// List of evm-call-message pre-checking errors. All state transition messages will
// be pre-checked before execution. If any invalidation detected, the corresponding
// error should be returned which is defined here.
//
// - If the pre-checking happens in the miner, then the transaction won't be packed.
// - If the pre-checking happens in the block processing procedure, then a "BAD BLOCk"
// error should be emitted.
var (
	// ErrNonceTooLow is returned if the nonce of a transaction is lower than the
	// one present in the local chain.
	ErrNonceTooLow = errors.New("nonce too low")

	// ErrNonceTooHigh is returned if the nonce of a transaction is higher than the
	// next one expected based on the local chain.
	ErrNonceTooHigh = errors.New("nonce too high")

	// ErrNonceMax is returned if the nonce of a transaction sender account has
	// maximum allowed value and would become invalid if incremented.
	ErrNonceMax = errors.New("nonce has max value")

	// ErrGasLimitTooHigh is returned if a transaction's gas limit exceeds the
	// per-transaction cap (EIP-7825, from Osaka).
	ErrGasLimitTooHigh = errors.New("transaction gas limit too high")

	// ErrGasLimitReached is returned by the gas pool if the amount of gas required
	// by a transaction is higher than what's left in the block.
	// Alias to common.ErrGasLimitReached to avoid import cycles.
	ErrGasLimitReached = common.ErrGasLimitReached

	// ErrInsufficientFundsForTransfer is returned if the transaction sender doesn't
	// have enough funds for transfer(topmost call only).
	ErrInsufficientFundsForTransfer = errors.New("insufficient funds for transfer")

	// ErrInsufficientFunds is returned if the total cost of executing a transaction
	// is higher than the balance of the user's account.
	ErrInsufficientFunds = errors.New("insufficient funds for gas * price + value")

	// ErrGasUintOverflow is returned when calculating gas usage.
	ErrGasUintOverflow = errors.New("gas uint64 overflow")

	// ErrIntrinsicGas is returned if the transaction is specified to use less gas
	// than required to start the invocation.
	ErrIntrinsicGas = errors.New("intrinsic gas too low")

	// ErrFloorDataGas is returned if the transaction's gas limit is below its
	// EIP-7623 calldata floor, or (Amsterdam) the intrinsic cost or the floor
	// exceeds the per-transaction cap.
	ErrFloorDataGas = errors.New("insufficient gas for floor data gas cost")

	// ErrTxTypeNotSupported is returned if a transaction is not supported in the
	// current network configuration.
	ErrTxTypeNotSupported = errors.New("transaction type not supported")

	// ErrInvalidBlobHashVersion is returned if a blob transaction carries a
	// versioned hash whose version byte is not the KZG one (EIP-4844).
	ErrInvalidBlobHashVersion = errors.New("blob hash has invalid version")

	// ErrSetCodeTxCreate is returned if a set-code (type-4) transaction has
	// no recipient (EIP-7702).
	ErrSetCodeTxCreate = errors.New("set code transaction must not be a create transaction")

	// ErrEmptyAuthList is returned if a set-code transaction carries an empty
	// authorization list (EIP-7702).
	ErrEmptyAuthList = errors.New("set code transaction with empty auth list")

	// ErrMaxInitCodeSizeExceeded is returned if a creation transaction's
	// initcode is larger than the EIP-3860 cap.
	ErrMaxInitCodeSizeExceeded = errors.New("max initcode size exceeded")

	// ErrTxTypeNotInProfile1 is returned for a transaction whose type is not
	// valid on an N42 Standard Profile 1 chain: types 0, 1, 2 and 4 are, and
	// 0x05 from pqTxBlock on (CheckProfile1TxType).
	ErrTxTypeNotInProfile1 = errors.New("transaction type is not valid on an N42 Profile-1 chain")

	// ErrBlobTxOnNativeChain is returned for a blob (type-3) transaction on
	// a Profile-1 chain: it has no blob sidecar network and its producers do
	// not account blob gas (decision O2). The Rust client refuses it with the
	// same words.
	ErrBlobTxOnNativeChain = errors.New("blob (EIP-4844, type 3) transactions are not supported on an N42-native chain")

	// ErrTipAboveFeeCap is a sanity error to ensure no one is able to specify a
	// transaction with a tip higher than the total fee cap.
	ErrTipAboveFeeCap = errors.New("max priority fee per gas higher than max fee per gas")

	// ErrTipVeryHigh is a sanity error to avoid extremely big numbers specified
	// in the tip field.
	ErrTipVeryHigh = errors.New("max priority fee per gas higher than 2^256-1")

	// ErrFeeCapVeryHigh is a sanity error to avoid extremely big numbers specified
	// in the fee cap field.
	ErrFeeCapVeryHigh = errors.New("max fee per gas higher than 2^256-1")

	// ErrFeeCapTooLow is returned if the transaction fee cap is less than the
	// the base fee of the block.
	ErrFeeCapTooLow = errors.New("max fee per gas less than block base fee")

	// ErrSenderNoEOA is returned if the sender of a transaction is a contract.
	ErrSenderNoEOA = errors.New("sender not an eoa")

	// ErrAlreadyDeposited already deposited
	ErrAlreadyDeposited = errors.New("already deposited")
)

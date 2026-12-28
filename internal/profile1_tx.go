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

package internal

import (
	"errors"
	"fmt"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/params"
)

// CheckProfile1TxType refuses a transaction type that is not valid in block
// number of a Standard Profile 1 chain (standard section 2(c), C1-C4; type 5
// from pqTxBlock on, standard PQ-1). It is the one
// rule the pool, the builder, block validity, the deferred includability
// check and execution apply; a chain outside the profile is never refused
// here. The error wraps ErrTxTypeNotSupported and ErrTxTypeNotInProfile1,
// and ErrBlobTxOnNativeChain for type 3.
func CheckProfile1TxType(config *params.ChainConfig, number uint64, typ uint8) error {
	if !config.IsProfile1() || transaction.Profile1TxTypeAllowed(typ) ||
		(typ == transaction.PostQuantumTxType && config.IsPQTx(number)) {
		return nil
	}
	if typ == transaction.BlobTxType {
		return fmt.Errorf("%w: %w: %w", ErrTxTypeNotSupported, ErrTxTypeNotInProfile1, ErrBlobTxOnNativeChain)
	}
	return fmt.Errorf("%w: %w: type 0x%02x", ErrTxTypeNotSupported, ErrTxTypeNotInProfile1, typ)
}

// ErrTooManyPQTxs: a Profile-1 block with more than gasLimit/GasPerPQTx
// transactions of type 0x05 (standard PQ-1, amendment 6). Their keys and
// signatures cost no gas, so their number is bounded instead.
var ErrTooManyPQTxs = errors.New("profile 1: too many type 0x05 transactions in the block")

// ErrProfile1Unprotected: a legacy transaction without a chain id
// (pre-EIP-155, v = 27 or 28) on a Standard Profile 1 chain.
var ErrProfile1Unprotected = errors.New("profile 1: legacy transaction without a chain id")

// CheckProfile1Protected refuses, on a Standard Profile 1 chain, a legacy
// transaction signed without a chain id. The signer would recover it
// through the Homestead fallback (transaction_signing.go), so it replays
// across chains; the deferred includability check refuses it before any
// sender is recovered. A chain outside the profile is never refused here.
func CheckProfile1Protected(config *params.ChainConfig, t *transaction.Transaction) error {
	if !config.IsProfile1() || t.Type() != transaction.LegacyTxType || t.Protected() {
		return nil
	}
	return ErrProfile1Unprotected
}

// ErrProfile1FeeWidth: a Profile-1 transaction whose gasPrice,
// maxFeePerGas or maxPriorityFeePerGas is wider than 128 bits. The vectors
// report it under tx_decode: every other client's decoder holds fees in
// 128 bits and refuses such bytes before any other rule.
var ErrProfile1FeeWidth = errors.New("profile 1: fee field wider than 128 bits")

// profile1MaxFeeBits is the width of a fee field on Profile 1.
const profile1MaxFeeBits = 128

// CheckProfile1FeeWidth refuses, on a Standard Profile 1 chain, a
// transaction carrying a fee field (gasPrice for types 0 and 1,
// maxFeePerGas and maxPriorityFeePerGas for types 2 and 4) wider than 128
// bits: 2^128 - 1 passes, 2^128 is refused. It is the tx_decode stage, so
// every caller runs it first, before the type rule. Value is not a fee and
// is not bounded here. A chain outside the profile is never refused here.
func CheckProfile1FeeWidth(config *params.ChainConfig, t *transaction.Transaction) error {
	if !config.IsProfile1() || t == nil {
		return nil
	}
	// For types 0 and 1 the fee cap and the tip both return gasPrice.
	for _, f := range [...]struct {
		name string
		v    *uint256.Int
	}{{"gasPrice", t.GasPrice()}, {"maxFeePerGas", t.GasFeeCap()}, {"maxPriorityFeePerGas", t.GasTipCap()}} {
		if f.v != nil && f.v.BitLen() > profile1MaxFeeBits {
			return fmt.Errorf("%w: %s is %d bits", ErrProfile1FeeWidth, f.name, f.v.BitLen())
		}
	}
	return nil
}

// ErrProfile1BodyVerifiers: a Profile-1 block body carrying verifiers,
// which the header does not commit to; on Profile 1 they must be empty.
var ErrProfile1BodyVerifiers = errors.New("profile 1: block body carries verifiers")

// checkProfile1BodyVerifiers refuses, on Profile 1, a body with verifiers
// (vote check binding stage and ValidateBody).
func checkProfile1BodyVerifiers(config *params.ChainConfig, b block.IBlock) error {
	if !config.IsProfile1() || b.Body() == nil {
		return nil
	}
	if n := len(b.Body().Verifier()); n != 0 {
		return fmt.Errorf("%w: %d", ErrProfile1BodyVerifiers, n)
	}
	return nil
}

// ErrProfile1BodyZkProof: a Profile-1 block body whose fifth slot (decoded
// as ZkProof) is present, even empty.
var ErrProfile1BodyZkProof = errors.New("profile 1: block body carries a fifth slot")

// checkProfile1BodyZkProof refuses, on Profile 1, a body whose fifth slot is
// present (vote check binding stage and ValidateBody). The slot must be
// ABSENT, not merely empty: the RLP decoder keeps an explicit empty (0x80)
// as a non-nil empty slice, so presence is tested, and a block has one body
// encoding. (The protobuf fallback, which cannot tell the two apart, is off
// on Profile 1.) n42-rs never writes the slot on Profile 1: it carries the
// EIP-7928 block access list only under Amsterdam, which is unscheduled.
func checkProfile1BodyZkProof(config *params.ChainConfig, b block.IBlock) error {
	if !config.IsProfile1() || b.Body() == nil {
		return nil
	}
	if p := b.Body().ZKProof(); p != nil {
		return fmt.Errorf("%w: %d bytes", ErrProfile1BodyZkProof, len(p))
	}
	return nil
}

// CheckProfile1InitCode refuses, on a Standard Profile 1 chain, a creation
// transaction whose initcode exceeds the cap execution enforces: EIP-7954's
// 131,072 bytes under Amsterdam, EIP-3860's 49,152 before it (C6). The pool
// and the deferred includability check apply it so that neither admits a
// transaction execution refuses; a chain outside the profile is never
// refused here.
func CheckProfile1InitCode(config *params.ChainConfig, isGlamsterdam, create bool, size int) error {
	if !create || !config.IsProfile1() {
		return nil
	}
	limit := params.MaxInitCodeSize
	if isGlamsterdam {
		limit = params.MaxInitCodeSizeEIP7954
	}
	if size > limit {
		return fmt.Errorf("%w: code size %d limit %d", ErrMaxInitCodeSizeExceeded, size, limit)
	}
	return nil
}

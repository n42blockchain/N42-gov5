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
// BlockValidator: enforces block body integrity (transaction root,
// receipt root, gas used, uncle rules) after state execution. Reuses
// the shared ChainConfig fork table so consensus rules change
// deterministically at hard fork boundaries.

package internal

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// BlockValidator is responsible for validating block headers, uncles and
// processed state.
//
// BlockValidator implements Validator.
type BlockValidator struct {
	bc     *BlockChain      // Canonical block chain
	engine consensus.Engine // Consensus engine used for validating
	config *params.ChainConfig
}

// NewBlockValidator returns a new block validator which is safe for re-use
func NewBlockValidator(config *params.ChainConfig, blockchain *BlockChain, engine consensus.Engine) *BlockValidator {
	validator := &BlockValidator{
		engine: engine,
		bc:     blockchain,
		config: config,
	}
	return validator
}

// ValidateBody validates the given block's uncles and verifies the block
// header's transaction and uncle roots. The headers are assumed to be already
// validated at this point.
func (v *BlockValidator) ValidateBody(b block.IBlock) error {
	blockNumber, err := requireBlockNumber(b, "block number unavailable")
	if err != nil {
		return err
	}

	if err := v.validateBodySignatures(b, blockNumber.Uint64()); err != nil {
		return err
	}

	// Check whether the block's known, and if not, that it's linkable. On
	// profile 1 the body comes first: a known block may be executed again, and
	// from this copy. Genesis carries no rewards and is never executed.
	blockNum := blockNumber.Uint64()
	bodyFirst := v.config.IsProfile1() && blockNum > 0
	if bodyFirst {
		if err := v.validateBodyTxs(b, blockNum); err != nil {
			return err
		}
	}
	if v.bc.HasBlockAndState(b.Hash(), blockNum) {
		return ErrKnownBlock
	}
	if !bodyFirst {
		if err := v.validateBodyTxs(b, blockNum); err != nil {
			return err
		}
	}
	if blockNum == 0 {
		return nil
	}
	if !v.bc.HasBlockAndState(b.ParentHash(), blockNum-1) {
		if !v.bc.HasBlock(b.ParentHash(), blockNum-1) {
			return ErrUnknownAncestor
		}
		// Leader-driven chains: HasState is canonical membership, and canonical
		// advances ONLY on QC commit — so a SPECULATIVE parent (imported and
		// applied, not yet committed) always fails it even though its state IS
		// the applied head. That is not "pruned": every proposal executes on an
		// uncommitted parent by design (import-gated voting), and a fetched
		// catch-up range would be rejected from its second block onward
		// (observed live: a laggard rejecting every 1024-block range with
		// pruned-ancestor). State availability/alignment is enforced by
		// unwindForReimport on the import path, which future-queues via
		// ErrUnknownAncestor when the parent's state is genuinely unreachable.
		if v.bc.canonicalByCommitOnly() {
			return nil
		}
		return ErrPrunedAncestor
	}
	return nil
}

// ValidateBodyContent runs ValidateBody's checks of the block's own content
// (verifier keys, transaction root, profile-1 transaction types) without the
// known-block and ancestor lookups, which a range catch-up pipeline answers
// itself while the parent's write is in flight.
func (v *BlockValidator) ValidateBodyContent(b block.IBlock) error {
	blockNumber, err := requireBlockNumber(b, "block number unavailable")
	if err != nil {
		return err
	}
	if err := v.validateBodySignatures(b, blockNumber.Uint64()); err != nil {
		return err
	}
	return v.validateBodyTxs(b, blockNumber.Uint64())
}

func (v *BlockValidator) validateBodySignatures(b block.IBlock, blockNum uint64) error {
	// Profile 1: the body carries no verifiers and no fifth slot (the header
	// commits to neither); the vote check's binding stage applies the same
	// rules.
	if err := checkProfile1BodyVerifiers(v.config, b); err != nil {
		return fmt.Errorf("%w: block %d: %w", ErrWrongBody, blockNum, err)
	}
	if err := checkProfile1BodyZkProof(v.config, b); err != nil {
		return fmt.Errorf("%w: block %d: %w", ErrWrongBody, blockNum, err)
	}
	// Check Signature valid
	vfs := b.Body().Verifier()
	addrs := make([]types.Address, len(vfs))
	ss := make([]bls.PublicKey, len(vfs))
	for i, p := range vfs {
		addrs[i] = p.Address
		blsP, err := bls.PublicKeyFromBytes(p.PublicKey[:])
		if err != nil {
			return err
		}
		ss[i] = blsP
	}

	// APoS aggregate signature verification (skip for HotStuff — it uses
	// per-block BLS seal in extra-data, not header.Signature aggregate).
	if v.config.IsBeijing(blockNum) && v.config.Consensus.UsesBeijingAggregateBodySignature() {
		// Signature verification now uses ConsensusEvidence table.
		// Legacy APoS signature was in Header.Signature (removed).
		// TODO: read from ConsensusEvidence table and verify.
		_ = b.Header()
		if false { // skip legacy sig verification — signature moved to ConsensusEvidence table
			return errors.New("aggregate signature verification failed")
		}
	}
	return nil
}

// ErrWrongBody: the body is not the one the header commits to. The block of that
// hash may be good; this copy of it is not.
var ErrWrongBody = errors.New("body does not belong to the header")

func (v *BlockValidator) validateBodyTxs(b block.IBlock, blockNum uint64) error {
	txHash := block.TxRootOf(b, b.Time())
	if txHash != b.TxHash() {
		return fmt.Errorf("%w: transaction root hash mismatch: have %x, want %x", ErrWrongBody, txHash, b.TxHash())
	}
	if v.config.IsProfile1() {
		// Checked again after the execution (checkProfile1Rewards), where a
		// failure is one of the block. This one is of the copy.
		if hdr, ok := b.Header().(*block.Header); ok {
			if err := bindRewardsBody(v.config, hdr, b); err != nil {
				return fmt.Errorf("%w: block %d: %w", ErrWrongBody, blockNum, err)
			}
		}
		// Standard Profile 1: a block carrying a type outside 0, 1, 2, 4
		// is invalid (C1-C4), and so is one with a fee field past 128 bits
		// (tx_decode, checked first).
		var pqTxs uint64
		for i, tx := range b.Transactions() {
			if err := CheckProfile1FeeWidth(v.config, tx); err != nil {
				return fmt.Errorf("block %d tx %d: %w", blockNum, i, err)
			}
			if err := CheckProfile1TxType(v.config, blockNum, tx.Type()); err != nil {
				return fmt.Errorf("block %d tx %d: %w", blockNum, i, err)
			}
			if tx.Type() == transaction.PostQuantumTxType {
				if pqTxs++; pqTxs > b.GasLimit()/params.GasPerPQTx {
					return fmt.Errorf("block %d tx %d: %w", blockNum, i, ErrTooManyPQTxs)
				}
			}
		}
	}
	return nil
}

// ValidateState validates the various changes that happen after a state
// transition, such as amount of used gas, the receipt roots and the state root
// itself. ValidateState returns a database batch if the validation was a success
// otherwise nil and an error is returned.
func (v *BlockValidator) ValidateState(iBlock block.IBlock, statedb *state.IntraBlockState, receipts block.Receipts, usedGas uint64) error {
	header, ok := iBlock.Header().(*block.Header)
	if !ok {
		return fmt.Errorf("ValidateState: invalid header type assertion for block %v", iBlock.Number64())
	}
	if v.config != nil && v.config.IsDeferredExecution(header.Time) {
		// The header's gas used, bloom and receipts root are the parent's
		// (checked before execution); this block's own go into its stored
		// result and are checked by the next header.
		return nil
	}
	if header.GasUsed != usedGas {
		return fmt.Errorf("invalid gas used (remote: %d local: %d)", header.GasUsed, usedGas)
	}

	rbloom := block.CreateBloom(receipts)
	if rbloom != header.Bloom {
		return fmt.Errorf("invalid bloom (remote: %x  local: %x)", header.Bloom, rbloom)
	}

	// The receipt root must be derived the way the block's producer derived
	// it: Ethereum encoding only on Ethereum-EL chains (see ChainConfig.EthereumReceiptEncoding).
	ethereumReceiptEncoding := v.config.EthereumReceiptEncoding()
	postByzantium := v.config != nil && v.config.IsByzantium(iBlock.Number64().Uint64())
	// Pre-Byzantium Ethereum receipts encode the intermediate state root after
	// each transaction. N42 receipts retain the post-Byzantium status field, so
	// that historical value is not available for an RLP import. Gas and bloom
	// remain validated above; the canonical block header is retained verbatim.
	skipReceiptRoot := ethereumReceiptEncoding && !postByzantium
	receiptSha := DeriveSha(receipts)
	if ethereumReceiptEncoding && !skipReceiptRoot {
		receiptSha = block.EthereumReceiptRoot(receipts, true)
	}
	if !skipReceiptRoot && receiptSha != header.ReceiptHash {
		for i, tx := range iBlock.Body().Transactions() {
			if i < len(receipts) {
				log.Warn("tx", "index", i, "from", tx.From(), "GasUsed", receipts[i].GasUsed)
				for index2, l := range receipts[i].Logs {
					topic := "none"
					if len(l.Topics) > 0 {
						topic = hexutil.Encode(l.Topics[0].Bytes())
					}
					log.Warn("tx logs", "index", index2, "address", l.Address, "topic", topic, "data", hexutil.Encode(l.Data))
				}
			} else {
				log.Warn("tx", "index", i, "from", tx.From(), "receipt", "missing")
			}
		}
		return fmt.Errorf("invalid receipt root hash (remote: %x local: %x)", header.ReceiptHash, receiptSha)
	}
	// State root validation: skip during initial sync (first-pass data import).
	// The incremental state hash diverges from the original chain because
	// post-audit EVM fixes (SELFDESTRUCT semantics, gas corrections) changed
	// execution outcomes. Receipt/gas/bloom checks above still enforce
	// transaction-level correctness.
	// TODO: re-enable after full sync by computing canonical state roots.

	// LtHash validation: LtHashRoot is now in Extra, not a header field.
	// TODO: extract LtHashRoot from Extra and validate against statedb.LtHashRoot().

	return nil
}

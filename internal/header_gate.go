// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal/consensus"
)

// CheckBlockHeader runs the consensus engine's import-time header rules, those
// against the parent included, without touching the body. A header whose parent
// is not stored fails with consensus.ErrUnknownAncestor.
func (bc *BlockChain) CheckBlockHeader(h block.IHeader) error {
	if bc.engine == nil {
		return consensus.ErrInternal
	}
	return bc.engine.VerifyHeader(bc, h, true)
}

// CheckBlockBody reports whether the body of blk is the one its header commits
// to. The hash of a block covers the header only, so another body can come with
// the same hash: a failure here is no verdict on the hash.
func (bc *BlockChain) CheckBlockBody(blk block.IBlock) error {
	hdr, ok := blk.Header().(*block.Header)
	if !ok {
		return errors.New("not a block header")
	}
	_, err := checkDeferredBinding(bc.chainConfig, hdr, blk)
	return err
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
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

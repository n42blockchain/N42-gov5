// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// maxUncles and uncleDepth bound a proof-of-work block's uncles: at most two,
// each the child of one of the block's 2nd to 7th generation ancestors.
const (
	maxUncles  = 2
	uncleDepth = 7
)

// validateUncles checks the uncles of a wire block against its ancestors, which
// ancestor finds by hash. Post-merge blocks have none.
//
// An uncle that an ancestor block has already paid isn't found: the uncles of
// stored blocks aren't kept.
func validateUncles(blk *block.Block, ancestor func(types.Hash) *block.Header, cfg *params.ChainConfig) error {
	header := blockHeader(blk)
	if len(blk.Uncles()) == 0 {
		return nil
	}
	if header.Difficulty == nil || header.Difficulty.IsZero() {
		return errors.New("uncles after the merge")
	}
	if len(blk.Uncles()) > maxUncles {
		return errors.New("too many uncles")
	}
	seen := map[types.Hash]bool{ethCompatibleBlockHash(blk, cfg): true}
	ancestors := map[types.Hash]*block.Header{}
	for i, h := 0, header.ParentHash; i < uncleDepth; i++ {
		a := ancestor(h)
		if a == nil {
			break
		}
		ancestors[h] = a
		h = a.ParentHash
	}
	for i, u := range blk.Uncles() {
		uncle := u.(*block.Header)
		hash := ethCompatibleHeaderHash(uncle, cfg)
		if seen[hash] {
			return fmt.Errorf("duplicate uncle %d", i)
		}
		seen[hash] = true
		if ancestors[hash] != nil {
			return fmt.Errorf("uncle %d is an ancestor", i)
		}
		parent := ancestors[uncle.ParentHash]
		if parent == nil || uncle.ParentHash == header.ParentHash {
			return fmt.Errorf("uncle %d's parent is not an ancestor", i)
		}
		if err := validateExecutionPayloadHeader(uncle, parent, cfg); err != nil {
			return fmt.Errorf("uncle %d: %w", i, err)
		}
	}
	return nil
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// refusingChain fails the write of one block and records what is pushed.
type refusingChain struct {
	common.IBlockChain
	refuse types.Hash
	err    error
	pushed []types.Hash
}

func (c *refusingChain) WriteBlockWithState(blk block.IBlock, receipts []*block.Receipt, ibs interface{}, nopay map[types.Address]*uint256.Int) error {
	if blk.Hash() == c.refuse {
		return c.err
	}
	return c.IBlockChain.WriteBlockWithState(blk, receipts, ibs, nopay)
}

func (c *refusingChain) SealedBlock(blk block.IBlock) error {
	c.pushed = append(c.pushed, blk.Hash())
	return nil
}

// TestRefusedOwnBlockIsNotKept: the leader's own write refuses a block. When
// the same parent is built again, the new block is written, pushed and
// proposed, and the refused one never leaves the node.
func TestRefusedOwnBlockIsNotKept(t *testing.T) {
	w, eng, refused, fresh := am38TwoSiblings(t)
	w.mu.Lock()
	delete(w.sealedOnParent, refused.ParentHash())
	freshTask := w.pendingTasks[eng.SealHash(fresh.Header())]
	refusedTask := *freshTask
	refusedTask.block = refused
	w.pendingTasks[eng.SealHash(refused.Header())] = &refusedTask
	w.sealedByHash[refused.Hash()] = refused
	w.sealedExec[refused.Hash()] = rawdb.ExecutedResult{}
	w.mu.Unlock()
	chain := &refusingChain{IBlockChain: w.chain, refuse: refused.Hash(), err: errors.New("live QMDB tree root does not reproduce sealed root")}
	w.chain = chain

	w.handleSealed(refused)
	if len(chain.pushed) != 0 || len(eng.proposed) != 0 {
		t.Fatalf("the refused block left: pushed %x, proposed %x", chain.pushed, eng.proposed)
	}
	w.handleSealed(fresh)
	if len(chain.pushed) != 1 || chain.pushed[0] != fresh.Hash() || len(eng.proposed) != 1 || eng.proposed[0] != fresh.Hash() {
		t.Fatalf("pushed %x, proposed %x, want only the new block %x", chain.pushed, eng.proposed, fresh.Hash())
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if _, ok := w.sealedExec[refused.Hash()]; ok || w.sealedByHash[refused.Hash()] != nil {
		t.Fatal("the refused block's result is still served to the next build")
	}
}

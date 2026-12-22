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
	w.pendingTasks[eng.SealHash(refused.Header())] = &task{block: refused, receipts: freshTask.receipts, state: freshTask.state,
		createdAt: freshTask.createdAt, nopay: freshTask.nopay}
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

// oneBlockPerView reserves a view for the first block that asks, as
// ConsensusEngine.ReserveSealedBlock does.
type oneBlockPerView struct {
	am38GateEngine
	view     map[types.Hash]uint64 // the view each block was sealed for
	reserved map[uint64]types.Hash
}

func (e *oneBlockPerView) SealedPushRefused(h block.IHeader) bool {
	v := e.view[h.Hash()]
	if have, ok := e.reserved[v]; ok && have != h.Hash() {
		return true
	}
	e.reserved[v] = h.Hash()
	return false
}

// TestRefusedOwnBlockThenALaterView: the write refuses this member's block in
// view 5. Nothing more goes out in view 5, not even another block. When the
// member leads again on the same parent, exactly the new block goes out, it is
// stored, and the next build on top of it succeeds.
func TestRefusedOwnBlockThenALaterView(t *testing.T) {
	f := mnTNewChainFixture(t)
	w := mnTBareWorker(t, f, nil)
	w.coinbase = f.Coinbase
	eng := &oneBlockPerView{am38GateEngine: am38GateEngine{superseded: map[types.Hash]bool{}},
		view: map[types.Hash]uint64{}, reserved: map[uint64]types.Hash{}}
	seal := func(view, nonce, value uint64) block.IBlock {
		t.Helper()
		f.nonces[f.Senders[0]] = nonce
		w.txsPool = &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(value)))}
		tk := mnTSealOneBlock(t, w, f)
		w.mu.Lock()
		w.pendingTasks[w.engine.SealHash(tk.block.Header())] = tk
		w.mu.Unlock()
		eng.view[tk.block.Hash()] = view
		if got := tk.block.Transactions(); len(got) != 1 || got[0].Nonce() != nonce {
			t.Fatalf("block with %d transactions, want one with nonce %d", len(got), nonce)
		}
		return tk.block
	}
	w.engine = eng
	refused, second, later := seal(5, 0, 1_000), seal(5, 0, 2_000), seal(12, 0, 3_000)
	chain := &refusingChain{IBlockChain: w.chain, refuse: refused.Hash(), err: errors.New("live QMDB tree root does not reproduce sealed root")}
	w.chain = chain

	w.handleSealed(refused)
	w.handleSealed(second)
	if len(chain.pushed) != 0 || len(eng.proposed) != 0 {
		t.Fatalf("view 5: pushed %x, proposed %x, want nothing", chain.pushed, eng.proposed)
	}
	w.handleSealed(later)
	if len(chain.pushed) != 1 || chain.pushed[0] != later.Hash() || len(eng.proposed) != 1 || eng.proposed[0] != later.Hash() {
		t.Fatalf("view 12: pushed %x, proposed %x, want only %x", chain.pushed, eng.proposed, later.Hash())
	}
	if !f.Chain.HasBlock(later.Hash(), later.Number64().Uint64()) || f.Chain.HasBlock(refused.Hash(), refused.Number64().Uint64()) {
		t.Fatal("the new block is not stored, or the refused one is")
	}
	child := seal(13, 1, 4_000)
	if child.ParentHash() != later.Hash() {
		t.Fatalf("the next block is built on %x, want %x", child.ParentHash(), later.Hash())
	}
	w.handleSealed(child)
	if len(eng.proposed) != 2 || eng.proposed[1] != child.Hash() || !f.Chain.HasBlock(child.Hash(), child.Number64().Uint64()) {
		t.Fatalf("the block on top was not written and proposed: %x", eng.proposed)
	}
}

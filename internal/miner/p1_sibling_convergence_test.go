// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"bytes"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// siblingChain reports a fixed lower-hash sibling at every height.
type siblingChain struct {
	common.IBlockChain
	low block.IBlock
}

func (c *siblingChain) LowestSiblingAtHeight(uint64, types.Hash) (block.IBlock, bool) {
	return c.low, c.low != nil
}
func (c *siblingChain) BadSibling(types.Hash) bool { return false }

// ownViewEngine is the AM38 fixture engine with the profile-1 switch.
type ownViewEngine struct {
	am38GateEngine
	p1 bool
}

func (e *ownViewEngine) OwnViewProposalsOnly() bool { return e.p1 }

// p1SiblingPair seals two blocks on the fixture head, both pending, and
// returns them ordered by hash (low, high), with no first-sealed record.
func p1SiblingPair(t *testing.T, p1 bool) (*worker, *ownViewEngine, block.IBlock, block.IBlock) {
	t.Helper()
	f := mnTNewChainFixture(t)
	eng := &ownViewEngine{am38GateEngine: am38GateEngine{superseded: map[types.Hash]bool{}}, p1: p1}
	w := mnTBareWorker(t, f, &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(1_000)))})
	w.coinbase = f.Coinbase
	a := mnTSealOneBlock(t, w, f)
	w.txsPool = &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(2_000)))}
	b := mnTSealOneBlock(t, w, f)
	if a.block.Hash() == b.block.Hash() || a.block.ParentHash() != b.block.ParentHash() {
		t.Fatal("test setup: want two different blocks on one parent")
	}
	w.engine = eng
	w.mu.Lock()
	w.pendingTasks[eng.SealHash(a.block.Header())] = a
	w.pendingTasks[eng.SealHash(b.block.Header())] = b
	delete(w.sealedOnParent, a.block.ParentHash())
	w.mu.Unlock()
	low, high := a.block, b.block
	if bytes.Compare(low.Hash().Bytes(), high.Hash().Bytes()) > 0 {
		low, high = high, low
	}
	w.chain = &siblingChain{IBlockChain: w.chain, low: low}
	return w, eng, low, high
}

// Control: off profile 1 the leader converges on the lower-hash sibling.
func TestSiblingConvergenceOffProfile1(t *testing.T) {
	w, eng, low, high := p1SiblingPair(t, false)
	w.handleSealed(high)
	if len(eng.proposed) != 1 || eng.proposed[0] != low.Hash() {
		t.Fatalf("proposed %x, want the lower-hash sibling %x", eng.proposed, low.Hash())
	}
}

// Profile 1: no convergence; the leader proposes the block it sealed.
func TestSiblingConvergenceDisabledOnProfile1(t *testing.T) {
	w, eng, low, high := p1SiblingPair(t, true)
	w.handleSealed(high)
	for _, h := range eng.proposed {
		if h == low.Hash() {
			t.Fatal("profile 1 re-proposed another block via sibling convergence")
		}
	}
	if len(eng.proposed) != 1 || eng.proposed[0] != high.Hash() {
		t.Fatalf("proposed %x, want the own sealed block %x", eng.proposed, high.Hash())
	}
}

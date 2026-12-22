// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// am38GateEngine is the fixture engine plus the HotStuff hooks handleSealed
// reads: the re-proposal gate and the proposal notification.
type am38GateEngine struct {
	mnTFakerEngine
	superseded map[types.Hash]bool
	proposed   []types.Hash
}

func (e *am38GateEngine) ReproposalSuperseded(h block.IHeader) bool {
	return e.superseded[h.Hash()]
}

func (e *am38GateEngine) NotifyBlockSealed(hash, _ types.Hash) {
	e.proposed = append(e.proposed, hash)
}

// am38TwoSiblings seals two different blocks on the fixture head: kept, the
// first sealed (recorded as the parent's candidate, its write still in
// flight), and fresh, sealed later in this view and registered as pending.
func am38TwoSiblings(t *testing.T) (*worker, *am38GateEngine, block.IBlock, block.IBlock) {
	t.Helper()
	f := mnTNewChainFixture(t)
	eng := &am38GateEngine{superseded: map[types.Hash]bool{}}

	w := mnTBareWorker(t, f, &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(1_000)))})
	w.coinbase = f.Coinbase
	kept := mnTSealOneBlock(t, w, f).block

	w.txsPool = &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(2_000)))}
	freshTask := mnTSealOneBlock(t, w, f)
	fresh := freshTask.block
	if kept.Hash() == fresh.Hash() || kept.ParentHash() != fresh.ParentHash() {
		t.Fatal("test setup: want two different blocks on one parent")
	}
	w.engine = eng
	w.recordSealedOnParent(kept.ParentHash(), kept)
	w.noteSealedSent(kept) // peers have it: it stays the candidate
	w.mu.Lock()
	w.pendingTasks[eng.SealHash(fresh.Header())] = freshTask
	w.mu.Unlock()
	return w, eng, kept, fresh
}

// Control: while the kept block is still proposable it is re-proposed and
// the fresh sibling is suppressed.
func TestAM38KeptBlockReproposedWhileInRange(t *testing.T) {
	w, eng, kept, fresh := am38TwoSiblings(t)
	w.handleSealed(fresh)
	if len(eng.proposed) != 1 || eng.proposed[0] != kept.Hash() {
		t.Fatalf("proposed %x, want only the kept block %x", eng.proposed, kept.Hash())
	}
	if got := w.firstSealedOnParent(kept.ParentHash()); got == nil || got.Hash() != kept.Hash() {
		t.Fatal("the kept block lost its candidate record")
	}
}

// AM38 item 6: the parent was recertified at a view >= the kept block's
// header view, so the kept block can never be voted again. It is not
// re-proposed; the fresh block becomes the candidate and is written and
// proposed.
func TestAM38SupersededBlockNotReproposed(t *testing.T) {
	w, eng, kept, fresh := am38TwoSiblings(t)
	eng.superseded[kept.Hash()] = true
	w.handleSealed(fresh)
	for _, h := range eng.proposed {
		if h == kept.Hash() {
			t.Fatal("re-proposed a block whose header view is at or below the lock")
		}
	}
	if len(eng.proposed) != 1 || eng.proposed[0] != fresh.Hash() {
		t.Fatalf("proposed %x, want the fresh block %x", eng.proposed, fresh.Hash())
	}
	if got := w.firstSealedOnParent(fresh.ParentHash()); got == nil || got.Hash() != fresh.Hash() {
		t.Fatal("the fresh block did not become the parent's candidate")
	}
}

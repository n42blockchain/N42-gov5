// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"testing"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
)

var _ reproposalAgeGate = (*hotstuff.HotStuff)(nil)

// ageGateEngine says which kept blocks are too old.
type ageGateEngine struct {
	am38GateEngine
	expired map[types.Hash]bool
	asked   int
}

func (e *ageGateEngine) ReproposalExpired(kept, _ block.IHeader) bool {
	e.asked++
	return e.expired[kept.Hash()]
}

func ageCase(t *testing.T) (*worker, *ageGateEngine, *refusingChain, block.IBlock, block.IBlock) {
	t.Helper()
	w, base, chain, kept, fresh := keptCase(t)
	w.noteSealedSent(kept)
	eng := &ageGateEngine{am38GateEngine: *base, expired: map[types.Hash]bool{kept.Hash(): true}}
	w.engine = eng
	return w, eng, chain, kept, fresh
}

// A kept block that is too old gives way: the fresh block is written, pushed
// and proposed and is the parent's candidate from then on. The next block on
// the parent does not displace it, and the old one never leaves again.
func TestKeptBlockTooOldGivesWay(t *testing.T) {
	w, eng, chain, kept, fresh := ageCase(t)
	w.handleSealed(fresh)
	if len(chain.pushed) != 1 || chain.pushed[0] != fresh.Hash() || len(eng.proposed) != 1 || eng.proposed[0] != fresh.Hash() {
		t.Fatalf("pushed %x, proposed %x, want only the fresh block %x", chain.pushed, eng.proposed, fresh.Hash())
	}
	if !w.chain.HasBlock(fresh.Hash(), fresh.Number64().Uint64()) {
		t.Fatal("the fresh block is not stored")
	}
	if got := w.firstSealedOnParent(fresh.ParentHash()); got == nil || got.Hash() != fresh.Hash() {
		t.Fatal("the fresh block is not the parent's candidate")
	}
	w.recordSealedOnParent(kept.ParentHash(), kept) // a late end of its write
	if got := w.firstSealedOnParent(fresh.ParentHash()); got.Hash() != fresh.Hash() {
		t.Fatal("the old block is the candidate again")
	}
}

// A kept block that is not too old goes out again as before.
func TestKeptBlockYoungIsProposedAgain(t *testing.T) {
	w, eng, chain, kept, fresh := ageCase(t)
	delete(eng.expired, kept.Hash())
	w.handleSealed(fresh)
	if eng.asked != 1 || len(chain.pushed) != 1 || chain.pushed[0] != kept.Hash() || len(eng.proposed) != 1 || eng.proposed[0] != kept.Hash() {
		t.Fatalf("asked %d times, pushed %x, proposed %x, want only the kept block %x", eng.asked, chain.pushed, eng.proposed, kept.Hash())
	}
}

// decidedChain has its head at the height of the sealed blocks.
type decidedChain struct {
	common.IBlockChain
	head block.IBlock
}

func (c decidedChain) CurrentBlock() block.IBlock { return c.head }

// Whatever its age the kept block stays while its write is queued or running:
// the writer sends it. At a decided height neither block goes out.
func TestKeptBlockTooOldStaysWhileWrittenOrDecided(t *testing.T) {
	for _, decided := range []bool{false, true} {
		w, eng, chain, kept, fresh := ageCase(t)
		if decided {
			w.chain = decidedChain{chain, kept}
		} else {
			w.mu.Lock()
			delete(w.sealedSent, kept.Hash())
			w.mu.Unlock()
			w.asyncWriter = &asyncBlockWriter{w: w, jobCh: make(chan *writeJob, 1), pending: []pendingWrite{{hash: kept.Hash(), number: kept.Number64().Uint64()}}}
		}
		w.handleSealed(fresh)
		if got := w.firstSealedOnParent(fresh.ParentHash()); len(chain.pushed)+len(eng.proposed) != 0 || got == nil || got.Hash() != kept.Hash() {
			t.Fatalf("decided %v: pushed %x, proposed %x, or the candidate is gone", decided, chain.pushed, eng.proposed)
		}
	}
}

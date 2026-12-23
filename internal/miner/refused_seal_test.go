// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"errors"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// refusingChain fails the write of one block and records what is pushed.
type refusingChain struct {
	common.IBlockChain
	refuse types.Hash
	err    error
	has    types.Hash // the chain claims to hold this block
	pushed []types.Hash
	noPush error // the push fails
}

func (c *refusingChain) HasBlock(hash types.Hash, number uint64) bool {
	return hash == c.has && hash != (types.Hash{}) || c.IBlockChain.HasBlock(hash, number)
}

func (c *refusingChain) WriteBlockWithState(blk block.IBlock, receipts []*block.Receipt, ibs interface{}, nopay map[types.Address]*uint256.Int) error {
	if blk.Hash() == c.refuse {
		return c.err
	}
	return c.IBlockChain.WriteBlockWithState(blk, receipts, ibs, nopay)
}

func (c *refusingChain) SealedBlock(blk block.IBlock) error {
	if c.noPush != nil {
		return c.noPush
	}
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
	delete(w.sealedSent, refused.Hash())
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

// keptCase seals two blocks on one parent; the first is its candidate, but
// nothing says that this node or a peer has it.
func keptCase(t *testing.T) (*worker, *am38GateEngine, *refusingChain, block.IBlock, block.IBlock) {
	t.Helper()
	w, eng, kept, fresh := am38TwoSiblings(t)
	w.mu.Lock()
	delete(w.sealedSent, kept.Hash())
	w.mu.Unlock()
	chain := &refusingChain{IBlockChain: w.chain}
	w.chain = chain
	return w, eng, chain, kept, fresh
}

// TestKeptBlockMustBeHeld: the parent's first sealed block goes out again only
// if a peer has it or the chain holds it; while its write is queued it waits.
// Otherwise it is forgotten and the fresh block goes out.
func TestKeptBlockMustBeHeld(t *testing.T) {
	for name, hold := range map[string]func(*worker, *refusingChain, block.IBlock){
		"never written":     nil,
		"sent to peers":     func(w *worker, _ *refusingChain, b block.IBlock) { w.noteSealedSent(b) },
		"held by the chain": func(_ *worker, c *refusingChain, b block.IBlock) { c.has = b.Hash() },
		"in the write queue": func(w *worker, _ *refusingChain, b block.IBlock) {
			w.asyncWriter = &asyncBlockWriter{w: w, pending: []pendingWrite{{hash: b.Hash(), number: b.Number64().Uint64()}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, eng, chain, kept, fresh := keptCase(t)
			if name == "in the write queue" { // the writer sends it after the write
				hold(w, chain, kept)
				w.handleSealed(fresh)
				if got := w.firstSealedOnParent(fresh.ParentHash()); len(chain.pushed)+len(eng.proposed) != 0 || got == nil || got.Hash() != kept.Hash() {
					t.Fatalf("pushed %x, proposed %x before the write ended, or the candidate is gone", chain.pushed, eng.proposed)
				}
				return
			}
			want := fresh.Hash()
			if hold != nil {
				hold(w, chain, kept)
				want = kept.Hash()
			}
			w.handleSealed(fresh)
			if len(chain.pushed) != 1 || chain.pushed[0] != want || len(eng.proposed) != 1 || eng.proposed[0] != want {
				t.Fatalf("pushed %x, proposed %x, want only %x", chain.pushed, eng.proposed, want)
			}
			if got := w.firstSealedOnParent(fresh.ParentHash()); got == nil || got.Hash() != want {
				t.Fatal("wrong candidate for the parent")
			}
		})
	}
}

// TestStaleOwnBlockIsNotProposedLater: a sibling was applied while this
// member's block waited for its write, so the write dropped it as stale. When
// the member leads again on the same parent, only the new block goes out.
func TestStaleOwnBlockIsNotProposedLater(t *testing.T) {
	w, eng, chain, stale, fresh := keptCase(t)
	w.mu.Lock()
	delete(w.sealedOnParent, stale.ParentHash())
	ft := w.pendingTasks[eng.SealHash(fresh.Header())]
	w.pendingTasks[eng.SealHash(stale.Header())] = &task{block: stale, receipts: ft.receipts, state: ft.state, createdAt: ft.createdAt, nopay: ft.nopay}
	w.mu.Unlock()
	chain.refuse, chain.err = stale.Hash(), internal.ErrStaleSeal
	w.handleSealed(stale)
	w.handleSealed(fresh)
	if len(chain.pushed) != 1 || chain.pushed[0] != fresh.Hash() || len(eng.proposed) != 1 || eng.proposed[0] != fresh.Hash() {
		t.Fatalf("pushed %x, proposed %x, want only %x", chain.pushed, eng.proposed, fresh.Hash())
	}
}

// TestSentBlockIsKeptWhenItsWriteFails: a block peers already have stays the
// parent's candidate; an identical rebuild's task is not dropped with it.
func TestSentBlockIsKeptWhenItsWriteFails(t *testing.T) {
	w, _, _, kept, fresh := keptCase(t)
	w.noteSealedSent(kept)
	if !w.keptIsHeld(kept) {
		t.Fatal("a sent block was forgotten")
	}
	sealhash := w.engine.SealHash(fresh.Header())
	w.forgetRefusedSeal(fresh, &task{block: fresh})
	if w.pendingTasks[sealhash] == nil {
		t.Fatal("the task of an identical rebuild was dropped")
	}
	w.forgetRefusedSeal(fresh, w.pendingTasks[sealhash])
	if w.pendingTasks[sealhash] != nil {
		t.Fatal("the failed task was not dropped")
	}
}

// slowWriteChain holds the write of one block until the test lets it go.
type slowWriteChain struct {
	*refusingChain
	slow             types.Hash
	entered, release chan struct{}
}

func (c *slowWriteChain) WriteBlockWithState(blk block.IBlock, receipts []*block.Receipt, ibs interface{}, nopay map[types.Address]*uint256.Int) error {
	if blk.Hash() == c.slow {
		close(c.entered)
		<-c.release
	}
	return c.refusingChain.WriteBlockWithState(blk, receipts, ibs, nopay)
}

// TestKeptBlockWaitsForItsAsyncWrite: with the asynchronous writer a second
// seal on the same parent arrives while the first block is being written.
// Nothing leaves before the write ends. If it succeeds, the first block goes
// out once; if it fails, it never does, and the next seal goes out instead.
func TestKeptBlockWaitsForItsAsyncWrite(t *testing.T) {
	for _, fails := range []bool{false, true} {
		w, eng, chain, kept, fresh := keptCase(t)
		w.mu.Lock()
		delete(w.sealedOnParent, kept.ParentHash())
		ft := w.pendingTasks[eng.SealHash(fresh.Header())]
		w.pendingTasks[eng.SealHash(kept.Header())] = &task{block: kept, receipts: ft.receipts, state: ft.state, createdAt: ft.createdAt, nopay: ft.nopay}
		w.mu.Unlock()
		if fails {
			chain.refuse, chain.err = kept.Hash(), errors.New("live QMDB tree root does not reproduce sealed root")
		}
		slow := &slowWriteChain{refusingChain: chain, slow: kept.Hash(), entered: make(chan struct{}), release: make(chan struct{})}
		w.chain = slow
		w.asyncWriter = newAsyncBlockWriter(w)

		w.handleSealed(kept)
		<-slow.entered
		w.handleSealed(fresh)
		if len(chain.pushed)+len(eng.proposed) != 0 {
			t.Fatalf("fails=%v: pushed %x, proposed %x before the write ended", fails, chain.pushed, eng.proposed)
		}
		close(slow.release)
		if !w.asyncWriter.Drain(10 * time.Second) {
			t.Fatal("the writer did not finish")
		}
		w.asyncWriter = nil
		want := kept.Hash()
		if fails {
			if len(chain.pushed)+len(eng.proposed) != 0 {
				t.Fatalf("the refused block left: pushed %x, proposed %x", chain.pushed, eng.proposed)
			}
			want = fresh.Hash()
			w.handleSealed(fresh)
		}
		if len(chain.pushed) != 1 || chain.pushed[0] != want || len(eng.proposed) != 1 || eng.proposed[0] != want {
			t.Fatalf("fails=%v: pushed %x, proposed %x, want only %x", fails, chain.pushed, eng.proposed, want)
		}
	}
}

// TestPushedBlockIsKeptWhenItsWriteFails: a block pushed before its write stays
// the parent's candidate when the write fails, because peers have it.
func TestPushedBlockIsKeptWhenItsWriteFails(t *testing.T) {
	w, _, chain, kept, fresh := keptCase(t)
	chain.refuse, chain.err = kept.Hash(), errors.New("disk error")
	w.noteSealedSent(kept)
	w.writeAndFinish(&writeJob{blk: kept, hash: kept.Hash(), blockNumber: kept.Number64().Uint64(),
		sealhash: w.engine.SealHash(kept.Header()), task: &task{block: kept}}) // the push reported an error
	if got := w.firstSealedOnParent(fresh.ParentHash()); got == nil || got.Hash() != kept.Hash() {
		t.Fatal("a block that peers have was forgotten")
	}
}

// TestStoredBlockIsTheCandidateAgain: the first write of a block fails and
// drops its record; an identical rebuild is then stored and sent. It must be
// the parent's candidate again, or a later seal would send a second block.
func TestStoredBlockIsTheCandidateAgain(t *testing.T) {
	w, eng, chain, kept, fresh := keptCase(t)
	w.mu.Lock()
	delete(w.sealedOnParent, kept.ParentHash())
	ft := w.pendingTasks[eng.SealHash(fresh.Header())]
	w.mu.Unlock()
	w.writeAndFinish(&writeJob{blk: kept, hash: kept.Hash(), parentHash: kept.ParentHash(), blockNumber: kept.Number64().Uint64(),
		sealhash: eng.SealHash(kept.Header()), receipts: ft.receipts,
		task: &task{block: kept, receipts: ft.receipts, state: ft.state, createdAt: ft.createdAt, nopay: ft.nopay}})
	if len(chain.pushed) != 1 || chain.pushed[0] != kept.Hash() {
		t.Fatalf("pushed %x, want %x", chain.pushed, kept.Hash())
	}
	if got := w.firstSealedOnParent(kept.ParentHash()); got == nil || got.Hash() != kept.Hash() {
		t.Fatal("the stored block is not the parent's candidate")
	}
}

// persistedEngine records the blocks reported as written.
type persistedEngine struct {
	*am38GateEngine
	persisted []types.Hash
}

func (e *persistedEngine) NotifyBlockPersisted(hash, _, _ types.Hash) {
	e.persisted = append(e.persisted, hash)
}

// TestOwnBlockWhosePushFailsIsReportedAsWritten: the block is not proposed, but
// it is the applied head here, and the engine has to know it.
func TestOwnBlockWhosePushFailsIsReportedAsWritten(t *testing.T) {
	w, gate, kept, fresh := am38TwoSiblings(t)
	w.mu.Lock()
	delete(w.sealedOnParent, kept.ParentHash())
	w.mu.Unlock()
	eng := &persistedEngine{am38GateEngine: gate}
	w.engine = eng
	w.chain = &refusingChain{IBlockChain: w.chain, noPush: errors.New("no peers")}

	w.handleSealed(fresh)
	if len(eng.persisted) != 1 || eng.persisted[0] != fresh.Hash() || len(gate.proposed) != 0 {
		t.Fatalf("persisted %x, proposed %x, want only %x written", eng.persisted, gate.proposed, fresh.Hash())
	}
}

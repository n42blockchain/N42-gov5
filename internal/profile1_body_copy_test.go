// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/params"
)

// A body that the header does not commit to is refused before the execution,
// and not as a fault of the block: the true body has the same hash.
func TestProfile1WrongBodyIsNoFaultOfTheBlock(t *testing.T) {
	bc, genesis, _ := newReaderTestChain(t)
	cfg := profile1RulesTestConfig()
	bc.chainConfig = cfg
	v := NewBlockValidator(cfg, bc, nil)
	none := hash.NilHash
	from := types.HexToAddress("0x4444444444444444444444444444444444444444")
	txs := []*transaction.Transaction{profile1TypedTx(transaction.DynamicFeeTxType, from)}
	body := func(change func(*block.Body)) *block.Block {
		b := block.NewBlock(&block.Header{
			Number: uint256.NewInt(2), ParentHash: genesis.Hash(), Difficulty: uint256.NewInt(1),
			TxHash: block.TxRootAt(txs, 0), WithdrawalsHash: &none,
		}, txs).(*block.Block)
		change(b.Body().(*block.Body))
		return b
	}
	right := body(func(*block.Body) {})
	if err := errors.Join(bc.CheckBlockBody(right), v.ValidateBodyContent(right)); err != nil {
		t.Fatalf("the true body: %v", err)
	}
	for name, change := range map[string]func(*block.Body){
		"transactions": func(b *block.Body) { b.Txs = nil },
		"rewards": func(b *block.Body) {
			b.Rewards = []*block.Reward{{Address: from, Amount: uint256.NewInt(1)}}
		},
		"verifiers": func(b *block.Body) { b.Verifiers = []*block.Verify{{Address: from}} },
		"proof":     func(b *block.Body) { b.ZkProof = []byte{1} },
	} {
		wrong := body(change)
		if wrong.Hash() != right.Hash() {
			t.Fatalf("%s: another hash", name)
		}
		if bc.CheckBlockBody(wrong) == nil {
			t.Errorf("%s: the copy passes", name)
		}
		if err := v.ValidateBodyContent(wrong); !errors.Is(err, ErrWrongBody) || errors.Is(err, consensus.ErrExecutionInvalid) {
			t.Errorf("%s: import says %v", name, err)
		}
	}
}

// wrongCopy is b with a rewards list that the header does not commit to.
func wrongCopy(b *block.Block) *block.Block {
	c := block.NewBlock(b.Header(), b.Transactions()).(*block.Block)
	c.Body().(*block.Body).Rewards = []*block.Reward{{Address: types.Address{1}, Amount: uint256.NewInt(1)}}
	return c
}

// A wrong copy in an import leaves the block unmarked, also when the block is
// known here.
func TestProfile1WrongCopyLeavesNoMark(t *testing.T) {
	bc := coreTNewChainFixture(t).Chain
	p1 := *bc.chainConfig
	p1.N42Profile = params.N42Profile1
	bc.chainConfig, bc.validator = &p1, NewBlockValidator(&p1, bc, bc.engine)
	next := coreTBuildEmptyChildBlock(bc.CurrentBlock().Header().(*block.Header), 10)
	for name, b := range map[string]*block.Block{"new": next, "known": bc.CurrentBlock().(*block.Block)} {
		if _, err := bc.InsertChain([]block.IBlock{wrongCopy(b)}); !errors.Is(err, ErrWrongBody) {
			t.Errorf("%s: %v", name, err)
		}
		if bc.BadSibling(b.Hash()) {
			t.Errorf("%s: marked", name)
		}
	}
}

// A wrong copy does not replace the true one in the queue.
func TestProfile1WrongCopyIsNotQueued(t *testing.T) {
	bc := coreTNewChainFixture(t).Chain
	p1 := *bc.chainConfig
	p1.N42Profile = params.N42Profile1
	bc.chainConfig = &p1
	none := hash.NilHash
	o := futureAuthOrphan(t, bc, 9)
	h := block.CopyHeader(o.Header().(*block.Header))
	h.TxHash, h.WithdrawalsHash = block.TxRootAt(nil, h.Time), &none
	b := block.NewBlock(h, nil).(*block.Block)
	if err := bc.AddFutureBlock(b); err != nil {
		t.Fatal(err)
	}
	if err := bc.AddFutureBlock(wrongCopy(b)); !errors.Is(err, ErrWrongBody) {
		t.Fatalf("the wrong copy: %v", err)
	}
	if q, ok := bc.futureBlocks.Get(b.Hash()); !ok || len(q.Body().Reward()) != 0 {
		t.Fatal("the true copy is not the one in the queue")
	}
}

// The import of a wrong copy leaves the true one in the queue.
func TestProfile1WrongCopyKeepsTheQueue(t *testing.T) {
	bc := coreTNewChainFixture(t).Chain
	p1 := *bc.chainConfig
	p1.N42Profile = params.N42Profile1
	bc.chainConfig, bc.validator = &p1, NewBlockValidator(&p1, bc, bc.engine)
	b := coreTBuildEmptyChildBlock(bc.CurrentBlock().Header().(*block.Header), 10)
	bc.futureBlocks.Add(b.Hash(), b)
	if _, err := bc.InsertChain([]block.IBlock{wrongCopy(b)}); !errors.Is(err, ErrWrongBody) {
		t.Fatal(err)
	}
	if q, ok := bc.futureBlocks.Get(b.Hash()); !ok || q != b {
		t.Fatal("the true copy is gone")
	}
}

// Genesis pays no dev block reward: its body is not compared.
func TestProfile1GenesisIsKnown(t *testing.T) {
	bc := coreTNewChainFixture(t).Chain
	p1 := *bc.chainConfig
	p1.N42Profile = params.N42Profile1
	hs := params.HotStuffConfig{}
	if p1.HotStuff != nil {
		hs = *p1.HotStuff
	}
	hs.DevBlockReward = params.NewDevReward(1)
	p1.HotStuff = &hs
	if err := NewBlockValidator(&p1, bc, nil).ValidateBody(bc.genesisBlock); !errors.Is(err, ErrKnownBlock) {
		t.Fatal(err)
	}
}

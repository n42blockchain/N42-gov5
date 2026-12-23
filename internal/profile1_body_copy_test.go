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
		if err := v.ValidateBodyContent(wrong); err == nil || errors.Is(err, consensus.ErrExecutionInvalid) {
			t.Errorf("%s: import says %v", name, err)
		}
	}
}

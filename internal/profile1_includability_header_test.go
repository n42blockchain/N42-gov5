// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/rlp"
)

// Block-level rules the import enforces and the vote check does not.

// The vote check reads blk.Transactions() but never binds them to the
// header's transactions root: CheckDeferredBlock (deferred_includable.go:45-130)
// has no TxHash comparison, and the wire decode keeps the sender's header
// as is (common/block/block.go:207-221). Import refuses the body in
// ValidateBody (blockchain_insert.go:104 -> block_validator.go:148-152). So a
// leader can show followers a body Y that passes the check under a header
// whose root commits to another body X; the votes go to the header's hash.
func TestP1VoteCheckDoesNotBindBodyToTxRoot(t *testing.T) {
	key, sender := v3Key(t)
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{sender: {Balance: v3SenderBalanceWei}})
	shown := []*transaction.Transaction{isoundDynamic(t, r, key, 0, types.Address{0x01}, uint256.NewInt(1), 21_000, nil)}
	committed := []*transaction.Transaction{isoundDynamic(t, r, key, 5, types.Address{0x02}, uint256.NewInt(1), 21_000, nil)}
	hdr := isoundHeader(r)
	hdr.TxHash = block.TxRootAt(committed, hdr.Time)

	// The block as a follower decodes it from the wire.
	var buf bytes.Buffer
	if err := block.NewBlock(hdr, shown).(*block.Block).EncodeRLP(&buf); err != nil {
		t.Fatal(err)
	}
	blk := new(block.Block)
	if err := rlp.DecodeBytes(buf.Bytes(), blk); err != nil {
		t.Fatal(err)
	}
	if blk.TxHash() != hdr.TxHash {
		t.Fatal("decode changed the header's transactions root")
	}
	if err := isoundCheck(r, blk.Header().(*block.Header), blk.Transactions()); err != nil {
		t.Fatalf("vote check refused: %v", err)
	}
	t.Log("vote check: PASS on the shown body")
	err := NewBlockValidator(r.cfg, nil, nil).ValidateBodyContent(blk)
	t.Logf("import ValidateBody: %v", err)
	if err == nil || !strings.Contains(err.Error(), "transaction root hash mismatch") {
		t.Fatalf("ValidateBodyContent = %v, want the root mismatch", err)
	}
}

// The header's withdrawalsRoot commits to the block's own rewards (not a
// deferred field). The vote check only requires it to be present
// (consensus/hotstuff/header_profile.go:452); import compares it with the
// executed rewards and the body's (profile1_rewards.go:27-42, called from
// state_processor.go:367). On P1 the rewards are the fixed devBlockReward to
// the coinbase and the faucet (consensus/hotstuff/adapter.go:811-822;
// apos.DoReward pays nothing without an Apos config), so the vote check
// could compute them.
func TestP1VoteCheckDoesNotVerifyRewardsRoot(t *testing.T) {
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{})
	hdr := isoundHeader(r)
	rewards := []*block.Reward{{Address: r.coinbase, Amount: r.reward}, {Address: r.faucet, Amount: r.reward}}
	bogus := types.Hash{0xba, 0xd0}
	hdr.WithdrawalsHash = &bogus
	err := checkProfile1Rewards(r.cfg, hdr, rewards, rewards)
	t.Logf("import rewards check: %v", err)
	if !errors.Is(err, ErrProfile1Rewards) {
		t.Fatalf("checkProfile1Rewards = %v, want ErrProfile1Rewards", err)
	}
}

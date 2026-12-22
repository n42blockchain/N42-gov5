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
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/rlp"
)

// The header/body binding stage of the vote check (deferred_binding.go),
// which CheckDeferredBlock runs before the per-transaction stages.

// bindingBlock is hdr with txs as a follower decodes it from the wire (the
// decode keeps the sender's header as is).
func bindingBlock(t *testing.T, hdr *block.Header, txs []*transaction.Transaction) *block.Block {
	t.Helper()
	return bindingBlockWith(t, hdr, &block.Body{Txs: txs, Rewards: bindingRewards})
}

// bindingRewards are the P1 rewards of the runner's chain, set by
// bindingHeader (devBlockReward to the coinbase and the faucet).
var bindingRewards []*block.Reward

// bindingBlockWith is hdr with body as a follower decodes it from the wire.
func bindingBlockWith(t *testing.T, hdr *block.Header, body *block.Body) *block.Block {
	t.Helper()
	var buf bytes.Buffer
	if err := block.NewBlockFromStorage(hdr.Hash(), hdr, body).EncodeRLP(&buf); err != nil {
		t.Fatal(err)
	}
	blk := new(block.Block)
	if err := rlp.DecodeBytes(buf.Bytes(), blk); err != nil {
		t.Fatal(err)
	}
	if blk.TxHash() != hdr.TxHash {
		t.Fatal("decode changed the header's transactions root")
	}
	return blk
}

// bindingHeader is a header committing to txs and to the block's rewards.
func bindingHeader(r *v3Runner, txs []*transaction.Transaction) *block.Header {
	hdr := isoundHeader(r)
	hdr.TxHash = block.TxRootAt(txs, hdr.Time)
	bindingRewards = []*block.Reward{{Address: r.coinbase, Amount: r.reward}, {Address: r.faucet, Amount: r.reward}}
	root := hash.DeriveSha(block.Rewards(bindingRewards))
	hdr.WithdrawalsHash = &root
	return hdr
}

// A leader shows followers a body Y under a header whose root commits to
// another body X. Y passes the includability check, and import would refuse
// the body (ValidateBody); the binding stage refuses it at the vote.
func TestP1VoteCheckBindsBodyToTxRoot(t *testing.T) {
	key, sender := v3Key(t)
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{sender: {Balance: v3SenderBalanceWei}})
	shown := []*transaction.Transaction{isoundDynamic(t, r, key, 0, types.Address{0x01}, uint256.NewInt(1), 21_000, nil)}
	committed := []*transaction.Transaction{isoundDynamic(t, r, key, 5, types.Address{0x02}, uint256.NewInt(1), 21_000, nil)}
	hdr := bindingHeader(r, committed)
	blk := bindingBlock(t, hdr, shown)
	if err := isoundCheck(r, hdr, blk.Transactions()); err != nil {
		t.Fatalf("includability refused the shown body: %v", err)
	}
	_, err := checkDeferredBinding(r.cfg, hdr, blk)
	t.Logf("binding: %v", err)
	if !errors.Is(err, ErrDeferredBinding) || !strings.Contains(err.Error(), "tx_root") {
		t.Fatalf("binding = %v, want the tx_root refusal", err)
	}
	err = NewBlockValidator(r.cfg, nil, nil).ValidateBodyContent(blk)
	if err == nil || !strings.Contains(err.Error(), "transaction root hash mismatch") {
		t.Fatalf("ValidateBodyContent = %v, want the root mismatch", err)
	}
}

// The header's withdrawalsRoot commits to the block's rewards, which on P1
// are the fixed devBlockReward to the coinbase and the faucet. Import
// compares it with the executed rewards; the binding stage computes them
// from the header and refuses a root that does not match.
func TestP1VoteCheckVerifiesRewardsRoot(t *testing.T) {
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{})
	hdr := bindingHeader(r, nil)
	bogus := types.Hash{0xba, 0xd0}
	hdr.WithdrawalsHash = &bogus
	_, err := checkDeferredBinding(r.cfg, hdr, bindingBlock(t, hdr, nil))
	t.Logf("binding: %v", err)
	if !errors.Is(err, ErrDeferredBinding) || !strings.Contains(err.Error(), "rewards_root") {
		t.Fatalf("binding = %v, want the rewards_root refusal", err)
	}
	rewards := []*block.Reward{{Address: r.coinbase, Amount: r.reward}, {Address: r.faucet, Amount: r.reward}}
	if err := checkProfile1Rewards(r.cfg, hdr, rewards, rewards); !errors.Is(err, ErrProfile1Rewards) {
		t.Fatalf("checkProfile1Rewards = %v, want ErrProfile1Rewards", err)
	}
	hdr.WithdrawalsHash = nil
	if _, err := checkDeferredBinding(r.cfg, hdr, bindingBlock(t, hdr, nil)); !errors.Is(err, ErrDeferredBinding) {
		t.Fatalf("absent withdrawalsRoot: %v, want the rewards_root refusal", err)
	}
}

// A block whose header commits to its body and its rewards passes the
// binding stage, and its rewards root is the one import accepts.
func TestP1VoteCheckBindingPassesMatchingBlock(t *testing.T) {
	key, sender := v3Key(t)
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{sender: {Balance: v3SenderBalanceWei}})
	txs := []*transaction.Transaction{isoundDynamic(t, r, key, 0, types.Address{0x01}, uint256.NewInt(1), 21_000, nil)}
	hdr := bindingHeader(r, txs)
	blk := bindingBlock(t, hdr, txs)
	if _, err := checkDeferredBinding(r.cfg, hdr, blk); err != nil {
		t.Fatalf("binding refused a matching block: %v", err)
	}
	if err := NewBlockValidator(r.cfg, nil, nil).ValidateBodyContent(blk); err != nil && strings.Contains(err.Error(), "root") {
		t.Fatalf("ValidateBodyContent: %v", err)
	}
	computed, ok := Profile1HeaderRewards(r.cfg, hdr)
	if !ok {
		t.Fatal("P1 rewards not computable from the header")
	}
	if err := checkProfile1Rewards(r.cfg, hdr, computed, computed); err != nil {
		t.Fatalf("import rewards check on the header's rewards: %v", err)
	}
}

// On Profile 1 the block body's verifiers must be empty and its fifth slot
// (decoded as ZkProof) absent; the header commits to neither. The vote
// check's binding stage refuses them (body_verifiers, body_zkproof), and so
// does import (ValidateBody). Each body goes through the RLP wire form, so
// an explicit empty fifth slot (0x80) arrives as it would from a peer.
func TestP1BodyVerifiersAndFifthSlot(t *testing.T) {
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{})
	hdr := bindingHeader(r, nil)
	for _, c := range []struct {
		name   string
		body   *block.Body
		reason string
		want   error
	}{
		{"four-element body", &block.Body{Rewards: bindingRewards}, "", nil},
		{"verifiers", &block.Body{Rewards: bindingRewards, Verifiers: []*block.Verify{{Address: types.Address{0x01}}}}, "body_verifiers", ErrProfile1BodyVerifiers},
		{"fifth slot non-empty", &block.Body{Rewards: bindingRewards, ZkProof: []byte{0x01}}, "body_zkproof", ErrProfile1BodyZkProof},
		{"fifth slot present and empty (0x80)", &block.Body{Rewards: bindingRewards, ZkProof: []byte{}}, "body_zkproof", ErrProfile1BodyZkProof},
	} {
		var buf bytes.Buffer
		if err := block.NewBlockFromStorage(hdr.Hash(), hdr, c.body).EncodeRLP(&buf); err != nil {
			t.Fatal(err)
		}
		content, _, err := rlp.SplitList(buf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		elems, err := rlp.CountValues(content)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{true: 5, false: 4}[c.body.ZkProof != nil]; elems != want {
			t.Fatalf("%s: block RLP has %d elements, want %d", c.name, elems, want)
		}
		blk := bindingBlockWith(t, hdr, c.body)
		if (c.body.ZkProof != nil) != (blk.Body().ZKProof() != nil) {
			t.Fatalf("%s: the wire round trip changed the fifth slot's presence", c.name)
		}
		reason, err := checkDeferredBinding(r.cfg, hdr, blk)
		t.Logf("%s: binding %q %v", c.name, reason, err)
		if reason != c.reason || (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Fatalf("%s: binding %q %v, want %q %v", c.name, reason, err, c.reason, c.want)
		}
		err = NewBlockValidator(r.cfg, nil, nil).ValidateBodyContent(blk)
		t.Logf("%s: import %v", c.name, err)
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Fatalf("%s: import %v, want %v", c.name, err, c.want)
		}
	}
}

// On Profile 1 the body's rewards list must be the one the header implies
// (the vote check's rewards_body rule; import compares the same root). A
// body with no rewards, another amount, or the two entries swapped is
// refused even though the header's withdrawalsRoot is right.
func TestP1VoteCheckBindsBodyRewards(t *testing.T) {
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{})
	hdr := bindingHeader(r, nil)
	right := bindingRewards
	other := new(uint256.Int).AddUint64(r.reward, 1)
	for _, c := range []struct {
		name    string
		rewards []*block.Reward
		ok      bool
	}{
		{"header's rewards", right, true},
		{"none", nil, false},
		{"other amount", []*block.Reward{{Address: r.coinbase, Amount: other}, right[1]}, false},
		{"swapped", []*block.Reward{right[1], right[0]}, false},
	} {
		blk := bindingBlockWith(t, hdr, &block.Body{Rewards: c.rewards})
		reason, err := checkDeferredBinding(r.cfg, hdr, blk)
		t.Logf("%s: %q %v", c.name, reason, err)
		if c.ok != (err == nil) || (!c.ok && reason != "rewards_body") {
			t.Fatalf("%s: %q %v", c.name, reason, err)
		}
		ierr := checkProfile1Rewards(r.cfg, hdr, right, c.rewards)
		if c.ok != (ierr == nil) {
			t.Fatalf("%s: import rewards check %v disagrees with the vote check", c.name, ierr)
		}
	}
}

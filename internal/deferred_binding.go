// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package internal

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/params"
)

// The header/body binding stage of the vote check: header fields that
// commit to the block's own content (not deferred results), compared with
// what this node checks, before any per-transaction rule. Without it a
// leader could show followers a body that passes the includability check
// under a header committing to another one, and the votes go to the
// header's hash. Each rule is one entry of deferredBindingRules; adding a
// header field is one function and one entry.

// ErrDeferredBinding: a header field does not commit to the block it came
// with.
var ErrDeferredBinding = errors.New("header does not commit to the block")

// deferredBindingRule is one header/body binding check.
type deferredBindingRule struct {
	name  string // the refusal reason
	check func(cfg *params.ChainConfig, hdr *block.Header, blk block.IBlock) error
}

// deferredBindingRules are evaluated in order; the first failure refuses.
var deferredBindingRules = []deferredBindingRule{
	{"body_frames", bindBodyFrames},
	{"tx_root", bindTxRoot},
	{"rewards_root", bindRewardsRoot},
	{"rewards_body", bindRewardsBody},
	{"body_verifiers", bindBodyVerifiers},
	{"body_zkproof", bindBodyZkProof},
}

// checkDeferredBinding runs the binding stage. On a refusal it returns the
// rule's name (the refusal reason) and an error naming it.
func checkDeferredBinding(cfg *params.ChainConfig, hdr *block.Header, blk block.IBlock) (string, error) {
	for _, r := range deferredBindingRules {
		if err := r.check(cfg, hdr, blk); err != nil {
			return r.name, fmt.Errorf("%w: %s: %w", ErrDeferredBinding, r.name, err)
		}
	}
	return "", nil
}

// bindBodyFrames: a Profile-1 block carries its transactions, never a frame
// list (checkBodyFrames, which import applies too).
func bindBodyFrames(cfg *params.ChainConfig, _ *block.Header, blk block.IBlock) error {
	return checkBodyFrames(cfg, blk)
}

// ErrFrameBodyRefused: a frame-referenced body (P1b, the throughput research
// line) on a chain that does not allow it.
var ErrFrameBodyRefused = errors.New("frame-referenced body refused on this chain")

// checkBodyFrames refuses a frame-referenced body on a chain that perf-only
// switches are refused on: no other client reads such a body, so accepting
// one from a leader would split the chain. The rule is the chain's, not the
// node's switches'.
func checkBodyFrames(cfg *params.ChainConfig, blk block.IBlock) error {
	if blk == nil || !params.PerfRestrictedChain(cfg) {
		return nil
	}
	if body, ok := blk.Body().(*block.Body); ok && body.IsFrameBody() {
		return fmt.Errorf("%w: %d frame hashes", ErrFrameBodyRefused, len(body.FrameHashes))
	}
	return nil
}

// bindBodyVerifiers: on Profile 1 the body carries no verifiers
// (checkProfile1BodyVerifiers, which import applies too).
func bindBodyVerifiers(cfg *params.ChainConfig, _ *block.Header, blk block.IBlock) error {
	return checkProfile1BodyVerifiers(cfg, blk)
}

// bindBodyZkProof: on Profile 1 the body's fifth slot is absent
// (checkProfile1BodyZkProof, which import applies too).
func bindBodyZkProof(cfg *params.ChainConfig, _ *block.Header, blk block.IBlock) error {
	return checkProfile1BodyZkProof(cfg, blk)
}

// bindTxRoot: the transactions the node checks are the ones the header's
// transactions root commits to, by the derivation ValidateBody uses
// (block_validator.go validateTxRoot). A frame body is bound through its
// frame hash list: each frame's bytes are checked against its hash when it is
// admitted, so the frames need not be resolved here.
func bindTxRoot(_ *params.ChainConfig, hdr *block.Header, blk block.IBlock) error {
	if body, ok := blk.Body().(*block.Body); ok && body.IsFrameBody() {
		if got := block.FrameTxRoot(body.FrameHashes); got != hdr.TxHash {
			return fmt.Errorf("frame transactions root %x, header %x", got, hdr.TxHash)
		}
		return nil
	}
	if got := block.TxRootAt(blk.Transactions(), hdr.Time); got != hdr.TxHash {
		return fmt.Errorf("transactions root %x, header %x", got, hdr.TxHash)
	}
	return nil
}

// bindRewardsRoot: on Profile 1 the header's withdrawalsRoot is the
// commitment to the block's rewards, which follow from the header alone
// (Profile1HeaderRewards); import compares the same root with the executed
// rewards (checkProfile1Rewards).
func bindRewardsRoot(cfg *params.ChainConfig, hdr *block.Header, _ block.IBlock) error {
	if !cfg.IsProfile1() {
		return nil
	}
	rewards, ok := Profile1HeaderRewards(cfg, hdr)
	if !ok {
		return nil
	}
	if hdr.WithdrawalsHash == nil {
		return errors.New("withdrawalsRoot absent")
	}
	if got := hash.DeriveSha(block.Rewards(rewards)); got != *hdr.WithdrawalsHash {
		return fmt.Errorf("withdrawalsRoot %x, rewards %x", *hdr.WithdrawalsHash, got)
	}
	return nil
}

// bindRewardsBody: on Profile 1 the body's rewards list is the one the
// header implies, compared as import compares it (checkProfile1Rewards:
// the derived root of the list).
func bindRewardsBody(cfg *params.ChainConfig, hdr *block.Header, blk block.IBlock) error {
	if !cfg.IsProfile1() {
		return nil
	}
	rewards, ok := Profile1HeaderRewards(cfg, hdr)
	if !ok {
		return nil
	}
	var body []*block.Reward
	if b := blk.Body(); b != nil {
		body = b.Reward()
	}
	if got, want := hash.DeriveSha(block.Rewards(body)), hash.DeriveSha(block.Rewards(rewards)); got != want {
		return fmt.Errorf("body rewards %x (%d), header rewards %x (%d)", got, len(body), want, len(rewards))
	}
	return nil
}

// Profile1HeaderRewards are the rewards Finalize pays a Profile-1 block, as
// the hotstuff engine computes them (consensus/hotstuff/adapter.go, Finalize):
// the staking reward function pays nothing without an Apos reward config
// (apos.DoReward), then the dev block reward goes to the coinbase and, when
// set, the same amount to the dev faucet. ok is false when the rewards do
// not follow from the header alone (an Apos reward config, or the eth-el
// compatibility mode); the stage then leaves the root to import.
func Profile1HeaderRewards(cfg *params.ChainConfig, hdr *block.Header) (rewards []*block.Reward, ok bool) {
	if cfg.Apos != nil && cfg.BeijingBlock != nil {
		return nil, false
	}
	hs := cfg.HotStuff
	if hs != nil && hs.EthELCompat {
		return nil, false
	}
	if hs == nil || !hs.DevBlockReward.Positive() {
		return nil, true
	}
	rewards = append(rewards, &block.Reward{Address: hdr.Coinbase, Amount: hs.DevBlockReward.Amount()})
	if fa := hs.DevFaucetAddress; fa != nil && !fa.IsNull() {
		rewards = append(rewards, &block.Reward{Address: *fa, Amount: hs.DevBlockReward.Amount()})
	}
	return rewards, true
}

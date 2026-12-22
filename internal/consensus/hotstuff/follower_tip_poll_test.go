// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
)

// followerTipQC is an H2-v4 commit QC over (view, blockHash) by signers.
func followerTipQC(setup *testSetup, identity H2V4ChainIdentity, view ViewNumber, blockHash types.Hash, signers []int) *QuorumCertificate {
	msg := H2V4CommitSigningMessage(identity, view, blockHash, types.Hash{})
	bitmap := make([]bool, len(setup.keys))
	var sigs []blscommon.Signature
	for _, i := range signers {
		bitmap[i] = true
		sigs = append(sigs, setup.keys[i].Sign(msg))
	}
	return &QuorumCertificate{View: view, BlockHash: blockHash, AggregateSignature: bls.AggregateSignatures(sigs).Marshal(), Signers: bitmap}
}

type tipCatchUp struct {
	hash   types.Hash
	number uint64
}

// A follower that receives no Decide (quiet chain) polls peers for their tip
// commit QC: the highest verified one is caught up to by number and
// committed once its block is applied; a second poll of the same tip is a
// no-op.
func TestFollowerTipPollCommitsVerifiedTip(t *testing.T) {
	setup := newTestSetup(t, 4)
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	tip, older := repeatedHash(0x30), repeatedHash(0x20)
	chain := &followerChain{missing: map[types.Hash]bool{tip: true}}
	f, err := NewDecideFollower(newFollowerTestEngine(t, setup), chain, noopFollowerP2P{}, identity)
	if err != nil {
		t.Fatal(err)
	}
	other := newTestSetup(t, 4)
	replies := []TipCommitQC{
		{QC: followerTipQC(setup, identity, 20, older, []int{0, 1, 2}), Number: 120, Peer: "a"},
		{QC: followerTipQC(setup, identity, 30, tip, []int{1, 2, 3}), Number: 130, Peer: "b"},
		// Forged: a higher view signed by keys outside the set.
		{QC: followerTipQC(other, identity, 99, repeatedHash(0x99), []int{0, 1, 2}), Number: 999, Peer: "c"},
	}
	var asked []tipCatchUp
	f.SetTipPoll(func(context.Context) []TipCommitQC { return replies }, func(h types.Hash, n uint64) {
		asked = append(asked, tipCatchUp{h, n})
		chain.mu.Lock()
		delete(chain.missing, h) // the range import applies the block
		chain.mu.Unlock()
	})

	if !f.PollTipNow(context.Background()) {
		t.Fatal("poll found no new verified tip")
	}
	if len(asked) != 1 || asked[0] != (tipCatchUp{tip, 130}) {
		t.Fatalf("catch-up requests %+v, want one to the verified tip 130", asked)
	}
	if len(chain.committed) != 1 || chain.committed[0] != tip {
		t.Fatalf("committed %v, want the verified tip", chain.committed)
	}
	if got := f.pollTip(context.Background()); got != tipPollUpToDate {
		t.Fatalf("second poll = %v, want up to date", got)
	}
	if len(asked) != 1 || len(chain.committed) != 1 {
		t.Fatalf("second poll acted: asked %+v committed %v", asked, chain.committed)
	}
}

// A peer's forged, below-quorum, foreign-chain or empty tip QC moves
// nothing: no catch-up, no commit, nothing pending.
func TestFollowerTipPollIgnoresUnverifiableTips(t *testing.T) {
	setup := newTestSetup(t, 4)
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	chain := &followerChain{missing: map[types.Hash]bool{}}
	f, err := NewDecideFollower(newFollowerTestEngine(t, setup), chain, noopFollowerP2P{}, identity)
	if err != nil {
		t.Fatal(err)
	}
	other := newTestSetup(t, 4)
	foreign := H2V4ChainIdentity{ChainID: 95, GenesisHash: identity.GenesisHash}
	tampered := followerTipQC(setup, identity, 30, repeatedHash(0x30), []int{0, 1, 2})
	tampered.BlockHash = repeatedHash(0x31) // signature no longer covers the hash
	replies := []TipCommitQC{
		{QC: followerTipQC(other, identity, 30, repeatedHash(0x30), []int{0, 1, 2}), Number: 130},
		{QC: followerTipQC(setup, identity, 31, repeatedHash(0x31), []int{0, 1}), Number: 131},
		{QC: followerTipQC(setup, foreign, 32, repeatedHash(0x32), []int{0, 1, 2}), Number: 132},
		{QC: tampered, Number: 131},
		{QC: &QuorumCertificate{}, Number: 1},
		{QC: nil, Number: 1},
	}
	asked := 0
	f.SetTipPoll(func(context.Context) []TipCommitQC { return replies }, func(types.Hash, uint64) { asked++ })
	if got := f.pollTip(context.Background()); got != tipPollNothing {
		t.Fatalf("poll = %v, want nothing verified", got)
	}
	if asked != 0 || len(chain.committed) != 0 || f.PendingCount() != 0 {
		t.Fatalf("unverifiable tips acted: asked %d committed %v pending %d", asked, chain.committed, f.PendingCount())
	}
}

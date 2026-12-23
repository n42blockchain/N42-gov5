// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	gosync "sync"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	comtypes "github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/internal/sync/v11"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/params"
)

// followerCommitChain is a keyless follower's commit authority over the
// harness chain: a block commits only once it is applied.
type followerCommitChain struct {
	c         *harnessChain
	mu        gosync.Mutex
	committed []comtypes.Hash
	// Commits above conflictAbove, if set, are refused as conflicting.
	conflictAbove uint64
	failing       bool // every commit fails
}

func (a *followerCommitChain) CommitToCanonical(h comtypes.Hash) error {
	if !a.c.HasAppliedBlock(h, 0) {
		return errors.New("committed block not applied")
	}
	b, _ := a.c.GetBlockByHash(h)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failing {
		return errors.New("no space left")
	}
	if n := b.Number64().Uint64(); a.conflictAbove != 0 && n > a.conflictAbove {
		return &consensus.ConflictingCommitError{Target: h, TargetNumber: n, Height: a.conflictAbove}
	}
	a.committed = append(a.committed, h)
	return nil
}

func (a *followerCommitChain) last() comtypes.Hash {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.committed) == 0 {
		return comtypes.Hash{}
	}
	return a.committed[len(a.committed)-1]
}

type noSubscribeP2P struct{}

func (noSubscribeP2P) SubscribeToTopic(string, ...pubsub.SubOpt) (*pubsub.Subscription, error) {
	return nil, errors.New("no gossip in this test")
}

// followerTipFixture is a bundle-joined keyless follower at 100 (no consensus
// service, so no block import notifier) and two peers at 130 on a quiet chain.
// The follower checks ranges once connect has set it as the source of names.
type followerTipFixture struct {
	net      *harnessNet
	all      []block.IBlock
	com      *hsCommittee
	vs       *hotstuff.ValidatorSet
	identity hotstuff.H2V4ChainIdentity
	commits  *followerCommitChain
	follower *hotstuff.DecideFollower
	peers    []*harnessPeer
}

func newFollowerTipFixture(t *testing.T) *followerTipFixture { return newFollowerTipFixtureAt(t, 130) }

// newFollowerTipFixtureAt has the peers at tip.
func newFollowerTipFixtureAt(t *testing.T, tip uint64) *followerTipFixture {
	t.Helper()
	return newFollowerRangeFixture(t, tip, nil)
}

// newFollowerRangeFixture has the peers at tip. Block n has the certificate of
// kind kindFor(n) for block n-2 in its header.
func newFollowerRangeFixture(t *testing.T, tip uint64, kindFor func(uint64) byte) *followerTipFixture {
	t.Helper()
	fx := &followerTipFixture{com: newHSCommittee(t, 4)}
	fx.all = []block.IBlock{anchorBlock(comtypes.Hash{}, 0, 0, headerExtra(t, 0, nil))}
	fx.identity = hotstuff.H2V4ChainIdentity{ChainID: 94, GenesisHash: fx.all[0].Hash()}
	t.Cleanup(syncanchor.SetForTest(syncanchor.Enforce)) // pinned on profile 1
	cfg := &params.ChainConfig{ChainID: big.NewInt(94), N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{}}
	for _, v := range fx.com.vals {
		cfg.HotStuff.Validators = append(cfg.HotStuff.Validators, params.HotStuffValidatorConfig{
			Address: v.Address.Hex(), BLSKey: hex.EncodeToString(v.PublicKey.Marshal()),
		})
	}
	h := hotstuff.New(cfg.HotStuff, cfg)
	fx.vs = h.Profile1ValidatorSet()
	fx.all = append(fx.all, fx.extend(t, fx.all, tip, 0, kindFor)...)
	fx.net = newHarnessNet(t, newHarnessChain(fx.all[:101]...))
	fx.peers = append(fx.peers,
		fx.net.addPeer(tip, harnessHonest, fx.all...),
		fx.net.addPeer(tip, harnessHonest, fx.all...))
	fx.commits = &followerCommitChain{c: fx.net.chain}
	f, err := hotstuff.NewDecideFollower(h, fx.commits, noSubscribeP2P{}, fx.identity)
	if err != nil {
		t.Fatal(err)
	}
	f.SetCatchUp(fx.net.svc.CatchUpToHash)
	f.SetTipPoll(fx.net.svc.RequestTipCommitQCs, fx.net.svc.CatchUpToCommitted)
	fx.follower = f
	return fx
}

// tipQC is an H2-v4 commit QC for block n signed by com over vs.
func (fx *followerTipFixture) tipQC(t *testing.T, com *hsCommittee, n uint64) *hotstuff.QuorumCertificate {
	t.Helper()
	v, target := hotstuff.ViewNumber(n+1), fx.all[n].Hash()
	return com.qc(t, fx.vs, v, target, hotstuff.H2V4CommitSigningMessage(fx.identity, v, target, comtypes.Hash{}))
}

func (fx *followerTipFixture) serveTip(qc *hotstuff.QuorumCertificate, n uint64) *int {
	var mu gosync.Mutex
	calls := 0
	fx.net.svc.tipCommitQCOverride = func(_ context.Context, _ peer.ID) (*v11.CommitQCReply, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return &v11.CommitQCReply{QC: qc, Headers: []*block.Header{fx.all[n].Header().(*block.Header)}}, nil
	}
	return &calls
}

func (fx *followerTipFixture) rangeRequests() int {
	n := 0
	for _, p := range fx.peers {
		n += p.askedCount()
	}
	return n
}

// Reproduction: a follower started from a snapshot bundle at 100, two peers
// at 130 holding a verified commit QC for 130, and no new Decide. The
// height tick is gated off for a follower (no consensus service), so nothing
// pulls; the tip poll fetches 101..130 and commits 130.
func TestFollowerTipPollCatchesUpQuietChain(t *testing.T) {
	fx := newFollowerTipFixture(t)
	fx.serveTip(fx.tipQC(t, fx.com, 130), 130)

	// Root cause: the 8 s tick (and the status kick) do nothing here.
	fx.net.svc.catchUpTick()
	if got := fx.net.chain.appliedNumber(); got != 100 || fx.rangeRequests() != 0 {
		t.Fatalf("tick moved the follower: applied %d, range requests %d", got, fx.rangeRequests())
	}

	if !fx.follower.PollTipNow(context.Background()) {
		t.Fatal("tip poll found no verified tip")
	}
	deadline := time.Now().Add(5 * time.Second)
	for fx.net.chain.appliedNumber() != 130 {
		if time.Now().After(deadline) {
			t.Fatalf("applied = %d, want 130", fx.net.chain.appliedNumber())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The pending commit lands on the follower's retry (here: the next poll).
	fx.follower.PollTipNow(context.Background())
	if got := fx.commits.last(); got != fx.all[130].Hash() {
		t.Fatalf("committed %x, want block 130", got[:4])
	}
	if fx.follower.PendingCount() != 0 {
		t.Fatalf("pending %d after commit", fx.follower.PendingCount())
	}
	if fx.follower.PollTipNow(context.Background()) {
		t.Fatal("an already committed tip counted as new")
	}
}

// A peer whose tip QC is forged (signed by keys outside the set), or
// verifies but is below quorum, moves nothing: no range request, no
// execution, no commit.
func TestFollowerTipPollIgnoresForgedTip(t *testing.T) {
	for name, build := range map[string]func(t *testing.T, fx *followerTipFixture) *hotstuff.QuorumCertificate{
		"foreign keys": func(t *testing.T, fx *followerTipFixture) *hotstuff.QuorumCertificate {
			// Signed by keys outside the set, bitmap claiming signers 0..2.
			other := newHSCommittee(t, 4)
			v, target := hotstuff.ViewNumber(131), fx.all[130].Hash()
			msg := hotstuff.H2V4CommitSigningMessage(fx.identity, v, target, comtypes.Hash{})
			var sigs []blscommon.Signature
			for i := 0; i < 3; i++ {
				sigs = append(sigs, other.keys[i].Sign(msg))
			}
			return &hotstuff.QuorumCertificate{View: v, BlockHash: target,
				AggregateSignature: bls.AggregateSignatures(sigs).Marshal(), Signers: []bool{true, true, true, false}}
		},
		"tampered hash": func(t *testing.T, fx *followerTipFixture) *hotstuff.QuorumCertificate {
			qc := fx.tipQC(t, fx.com, 129)
			qc.BlockHash = fx.all[130].Hash()
			return qc
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFollowerTipFixture(t)
			calls := fx.serveTip(build(t, fx), 130)
			if fx.follower.PollTipNow(context.Background()) {
				t.Fatal("forged tip accepted")
			}
			time.Sleep(50 * time.Millisecond)
			if *calls != 2 {
				t.Fatalf("tip requests = %d, want one per peer", *calls)
			}
			if got := fx.net.chain.appliedNumber(); got != 100 || fx.rangeRequests() != 0 {
				t.Fatalf("forged tip moved the follower: applied %d, range requests %d", got, fx.rangeRequests())
			}
			if fx.commits.last() != (comtypes.Hash{}) || fx.follower.PendingCount() != 0 {
				t.Fatal("forged tip committed or left pending")
			}
		})
	}
}

// One poll asks at most tipCommitQCMaxPeers peers.
func TestRequestTipCommitQCsBoundsPeers(t *testing.T) {
	fx := newFollowerTipFixture(t)
	for i := 0; i < 5; i++ {
		fx.net.addPeer(130, harnessHonest, fx.all...)
	}
	calls := fx.serveTip(fx.tipQC(t, fx.com, 130), 130)
	got := fx.net.svc.RequestTipCommitQCs(context.Background())
	if *calls != tipCommitQCMaxPeers || len(got) != tipCommitQCMaxPeers {
		t.Fatalf("asked %d peers, %d replies; want %d", *calls, len(got), tipCommitQCMaxPeers)
	}
	for _, r := range got {
		if r.Number != 130 || r.QC.BlockHash != fx.all[130].Hash() {
			t.Fatalf("reply %+v", r)
		}
	}
	// A reply whose header is not the QC's block carries no number.
	fx.net.svc.tipCommitQCOverride = func(context.Context, peer.ID) (*v11.CommitQCReply, error) {
		return &v11.CommitQCReply{QC: fx.tipQC(t, fx.com, 130), Headers: []*block.Header{fx.all[129].Header().(*block.Header)}}, nil
	}
	if got := fx.net.svc.RequestTipCommitQCs(context.Background()); len(got) != 0 {
		t.Fatalf("mismatched header accepted: %+v", got)
	}
}

// Contrast: a member (consensus service running, so the tick is on) at the
// same bundle head catches up on the tick
// alone: the peers' Status claims are current on a quiet chain and
// commit_qc/1 anchors the tail the embedded QCs leave held.
func TestMemberTickCatchesUpQuietChainFromBundleHead(t *testing.T) {
	all := anchorChain(130, allVerified)
	net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
	net.addPeer(130, harnessHonest, all...)
	net.addPeer(130, harnessHonest, all...)
	net.svc.commitQCAnchorOverride = func(_ peer.ID, req syncwire.CommitQCRequest) ([]*block.Header, comtypes.Hash, bool) {
		if req.Number != 130 {
			return nil, comtypes.Hash{}, false
		}
		return []*block.Header{all[130].Header().(*block.Header)}, all[130].Hash(), true
	}
	net.svc.catchUpTick()
	if got := net.chain.appliedNumber(); got != 130 {
		t.Fatalf("applied = %d, want 130", got)
	}
}

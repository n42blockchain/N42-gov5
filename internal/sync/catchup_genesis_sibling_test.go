package sync

import (
	"context"
	"encoding/hex"
	"math/big"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	comtypes "github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/sync/v11"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/params"
)

// Chain start under the profile-1 timer floor: the VIEW-1 leader sealed
// block 1 (A1) and the node applied it, the view timed out, and a later
// view committed a sibling block 1 (B1) on genesis. The committed head is
// still genesis, so the equal-height fork recovery (which keys off a
// consensus head block above genesis) never applied: every round fetched
// 1..target without branch-switch authority, B1 was refused as a passive
// sibling switch, and the node stayed at height 0 (chain 4351, follower f1).

// genesisSiblingNet is a node whose applied head is the abandoned A1 and
// whose committed (canonical) head is genesis, with peers serving the
// committed branch B1..B5.
func genesisSiblingNet(t *testing.T, applyA1 func(c *harnessChain, a1 block.IBlock)) (*harnessNet, *harnessChain, []block.IBlock) {
	t.Helper()
	base := harnessBase(0)
	genesis := base[0]
	a1 := harnessBlock(genesis.Hash(), 1, 0xa1)
	committed := harnessExtend(genesis, 5, 0xb1)
	chain := newHarnessChain(genesis)
	applyA1(chain, a1)
	if chain.appliedNumber() != 1 || chain.head.Hash() != a1.Hash() {
		t.Fatalf("setup: applied head is not A1")
	}
	chain.canonLag = 1 // nothing committed yet: the canonical head is genesis
	net := newHarnessNet(t, chain)
	for i := 0; i < 3; i++ {
		net.addPeer(5, harnessHonest, append([]block.IBlock{genesis}, committed...)...)
	}
	return net, chain, committed
}

// ownSealed applies A1 as the leader's own block: written straight onto
// the applied head by the miner, never through an import.
func ownSealed(c *harnessChain, a1 block.IBlock) {
	c.known[a1.Hash()] = a1
	c.head = a1
}

// pushed applies A1 as a block received by direct push (plain InsertChain).
func pushed(c *harnessChain, a1 block.IBlock) {
	if _, err := c.InsertChain([]block.IBlock{a1}); err != nil {
		panic(err)
	}
}

func requireOnCommittedBranch(t *testing.T, chain *harnessChain, committed []block.IBlock) {
	t.Helper()
	if got := chain.appliedNumber(); got != 5 {
		t.Fatalf("applied head = %d, want 5 (stuck on the abandoned sibling)", got)
	}
	if chain.head.Hash() != committed[4].Hash() {
		t.Fatalf("applied head is not the committed branch")
	}
	if chain.switchCount() != 1 {
		t.Fatalf("branch switches = %d, want exactly 1", chain.switchCount())
	}
}

// (a) A validator's own VIEW-1 block is applied; a verified CommitQC names
// the sibling branch. The node must switch to it and continue.
func TestCatchUpGenesisSiblingOwnBlockSwitches(t *testing.T) {
	net, chain, committed := genesisSiblingNet(t, ownSealed)
	net.svc.CatchUpTo(5) // target from a verified CommitQC
	requireOnCommittedBranch(t, chain, committed)
}

// (b) The applied A1 was received by push (not this node's block).
func TestCatchUpGenesisSiblingPushedBlockSwitches(t *testing.T) {
	net, chain, committed := genesisSiblingNet(t, pushed)
	net.svc.CatchUpTo(5)
	requireOnCommittedBranch(t, chain, committed)
}

// (c) A keyless follower: the Decide's verified CommitQC names B1 by hash
// (DecideFollower -> CatchUpToHash), after B1's body was seen on the push
// path and future-queued (observeCatchUpBlock binds hash -> number).
func TestCatchUpGenesisSiblingFollowerDecideSwitches(t *testing.T) {
	net, chain, committed := genesisSiblingNet(t, pushed)
	// B1 arrives by push: refused as a passive sibling switch.
	if _, err := chain.InsertChain([]block.IBlock{committed[0]}); err == nil {
		t.Fatal("a pushed sibling must not switch the applied branch")
	}
	net.svc.observeCatchUpBlock(committed[0].Hash(), 1)
	net.svc.CatchUpToHash(committed[0].Hash())
	// The Decide of B5 later (tip poll / next Decide) carries the number.
	net.svc.CatchUpToCommitted(committed[4].Hash(), 5)
	waitApplied(t, chain, 5)
	requireOnCommittedBranch(t, chain, committed)
}

// waitApplied waits for the asynchronous catch-up worker (CatchUpToHash and
// observeCatchUpBlock enqueue on their own goroutine).
func waitApplied(t *testing.T, c *harnessChain, want uint64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for c.appliedNumber() != want {
		if time.Now().After(deadline) {
			t.Fatalf("applied = %d, want %d", c.appliedNumber(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// (c) end to end on a real keyless DecideFollower under the profile-1
// anchor gate (enforce): the verified commit QC for the sibling branch's
// tip drives the catch-up, the range executes only as far as the QC
// anchors it, the abandoned A1 is switched off and the commit lands.
func TestFollowerGenesisSiblingCommitSwitches(t *testing.T) {
	t.Cleanup(syncanchor.SetForTest(syncanchor.Enforce))
	genesis := anchorChain(0, allVerified)[0]
	a1 := anchorBlock(genesis.Hash(), 1, 0xa1, fakeExtra(1, 0, comtypes.Hash{}))
	branch := anchorExtend([]block.IBlock{genesis}, 5, 0xb1, allVerified)
	chain := newHarnessChain(genesis)
	if _, err := chain.InsertChain([]block.IBlock{a1}); err != nil {
		t.Fatal(err)
	}
	chain.canonLag = 1
	net := newHarnessNet(t, chain)
	net.addPeer(5, harnessHonest, branch...)
	net.addPeer(5, harnessHonest, branch...)

	com := newHSCommittee(t, 4)
	identity := hotstuff.H2V4ChainIdentity{ChainID: 4351, GenesisHash: genesis.Hash()}
	cfg := &params.ChainConfig{ChainID: big.NewInt(4351), N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{}}
	for _, v := range com.vals {
		cfg.HotStuff.Validators = append(cfg.HotStuff.Validators, params.HotStuffValidatorConfig{
			Address: v.Address.Hex(), BLSKey: hex.EncodeToString(v.PublicKey.Marshal()),
		})
	}
	h := hotstuff.New(cfg.HotStuff, cfg)
	commits := &followerCommitChain{c: chain}
	f, err := hotstuff.NewDecideFollower(h, commits, noSubscribeP2P{}, identity)
	if err != nil {
		t.Fatal(err)
	}
	f.SetCatchUp(net.svc.CatchUpToHash)
	f.SetTipPoll(net.svc.RequestTipCommitQCs, net.svc.CatchUpToCommitted)
	v, target := hotstuff.ViewNumber(12), branch[4].Hash()
	qc := com.qc(t, h.Profile1ValidatorSet(), v, target, hotstuff.H2V4CommitSigningMessage(identity, v, target, comtypes.Hash{}))
	net.svc.tipCommitQCOverride = func(context.Context, peer.ID) (*v11.CommitQCReply, error) {
		return &v11.CommitQCReply{QC: qc, Headers: []*block.Header{branch[4].Header().(*block.Header)}}, nil
	}

	if !f.PollTipNow(context.Background()) {
		t.Fatal("tip poll found no verified tip")
	}
	waitApplied(t, chain, 5)
	if chain.head.Hash() != target || chain.switchCount() != 1 {
		t.Fatalf("applied head not the committed tip after one switch (switches %d)", chain.switchCount())
	}
	f.PollTipNow(context.Background()) // the pending commit retries
	if got := commits.last(); got != target {
		t.Fatalf("committed %x, want the sibling branch tip", got[:4])
	}
}

// Safety: a peer's height claim (no verified CommitQC) never authorizes
// leaving the applied sibling.
func TestCatchUpGenesisSiblingPeerClaimHasNoAuthority(t *testing.T) {
	net, chain, _ := genesisSiblingNet(t, pushed)
	net.drain(3) // CatchUp(): advertised heights only
	if chain.switchCount() != 0 {
		t.Fatal("a peer height claim switched the applied branch")
	}
	if chain.appliedNumber() != 1 {
		t.Fatalf("applied head moved to %d without a CommitQC", chain.appliedNumber())
	}
}

// Above genesis the existing equal-height fork recovery still applies: the
// applied block 3 is an abandoned sibling, the committed head is 2.
func TestCatchUpSiblingAboveGenesisSwitches(t *testing.T) {
	all := harnessBase(2)
	a3 := harnessBlock(all[2].Hash(), 3, 0xa3)
	committed := harnessExtend(all[2], 6, 0xb3)
	chain := newHarnessChain(append(all, a3)...)
	chain.canonLag = 1
	net := newHarnessNet(t, chain)
	for i := 0; i < 3; i++ {
		net.addPeer(6, harnessHonest, append(append([]block.IBlock{}, all...), committed...)...)
	}
	net.svc.CatchUpTo(6)
	if chain.appliedNumber() != 6 || chain.head.Hash() != committed[3].Hash() || chain.switchCount() != 1 {
		t.Fatalf("applied %d switches %d, want the committed block 6 after one switch",
			chain.appliedNumber(), chain.switchCount())
	}
}

// Adversarial (review finding F2): the committed head is genesis, the node
// applied the abandoned A1 and a verified CommitQC target (5) grants
// branch-switch authority. Every peer serves a DIFFERENT height-1 branch X1..X5
// that no QC anchors (no header embeds a QC naming any of its blocks). Under
// the anchor gate in enforce mode the authority must not be usable to leave A1
// for X: nothing of X may execute and the applied head must stay A1.
//
// Limits: the harness cannot express "the CommitQC names a block of the real
// committed branch" together with peers that only serve X, so the anchored
// side (B) is simply absent from the network; the test pins that authority
// alone, without an anchor, never switches branches.
func TestCatchUpGenesisSiblingUnanchoredBranchNotAdopted(t *testing.T) {
	t.Cleanup(syncanchor.SetForTest(syncanchor.Enforce))
	genesis := anchorChain(0, allVerified)[0]
	a1 := anchorBlock(genesis.Hash(), 1, 0xa1, fakeExtra(1, 0, comtypes.Hash{}))
	// kindFor == nil: X carries no embedded QC, so nothing anchors it.
	x := anchorExtend([]block.IBlock{genesis}, 5, 0xc1, nil)
	chain := newHarnessChain(genesis)
	if _, err := chain.InsertChain([]block.IBlock{a1}); err != nil {
		t.Fatal(err)
	}
	chain.canonLag = 1 // committed head is genesis
	net := newHarnessNet(t, chain)
	net.svc.cfg.blockImportNotifier = &fakeAnchorVerifier{}
	net.svc.claimQuorum.Store(1)
	for i := 0; i < 3; i++ {
		net.addPeer(5, harnessHonest, append([]block.IBlock{genesis}, x...)...)
	}

	net.svc.CatchUpTo(5) // verified CommitQC target > 0 => genesisForkRecovery
	net.svc.CatchUpTo(5) // a retry must not change the outcome

	if chain.switchCount() != 0 {
		t.Fatalf("switched onto an unanchored branch (%d switches)", chain.switchCount())
	}
	if chain.head.Hash() != a1.Hash() || chain.appliedNumber() != 1 {
		t.Fatalf("applied head moved off A1 to height %d", chain.appliedNumber())
	}
	for _, b := range x {
		if n := chain.perHash[b.Hash()]; n != 0 {
			t.Fatalf("unanchored block %d executed %d times", b.Number64().Uint64(), n)
		}
		if chain.appliedLocked(b.Hash()) {
			t.Fatalf("unanchored block %d is on the applied lineage", b.Number64().Uint64())
		}
	}
}

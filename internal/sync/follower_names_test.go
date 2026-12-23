// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"slices"
	gosync "sync"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/params"
)

// followedNet is a boundNet on a node without a consensus service: a real
// DecideFollower names the blocks, and the blocks are really sealed.
type followedNet struct {
	*boundNet
	com *hsCommittee
	hs  *hotstuff.HotStuff
	id  hotstuff.H2V4ChainIdentity
	f   *hotstuff.DecideFollower

	mu        gosync.Mutex
	committed []types.Hash
	ranges    []types.Hash // requests for a certified block
}

// CommitToCanonical commits a block once it is applied.
func (x *followedNet) CommitToCanonical(h types.Hash) error {
	if !x.c.HasAppliedBlock(h, 0) {
		return errors.New("committed block not applied")
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.committed = append(x.committed, h)
	return nil
}

func newFollowedNet(t *testing.T) *followedNet {
	t.Helper()
	x := &followedNet{boundNet: newBoundNet(t), com: newHSCommittee(t, 4),
		id: hotstuff.H2V4ChainIdentity{ChainID: 94, GenesisHash: types.Hash{7}}}
	cfg := &params.ChainConfig{ChainID: big.NewInt(94), N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{}}
	for _, v := range x.com.vals {
		cfg.HotStuff.Validators = append(cfg.HotStuff.Validators, params.HotStuffValidatorConfig{
			Address: v.Address.Hex(), BLSKey: hex.EncodeToString(v.PublicKey.Marshal()),
		})
	}
	x.hs = hotstuff.New(cfg.HotStuff, cfg)
	f, err := hotstuff.NewDecideFollower(x.hs, x, noSubscribeP2P{}, x.id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	f.SetCatchUp(func(h types.Hash) {
		x.mu.Lock()
		x.ranges = append(x.ranges, h)
		x.mu.Unlock()
		x.s.CatchUpToHash(h)
	})
	x.f = f
	x.s.catchUpRunner = func(uint64) bool { return false } // the peer serves by hash only
	x.s.SetBlockImportNotifier(nil)
	x.s.SetBlockNamer(f)
	f.SetBodyHere(x.s.BlockBodyHere)
	if !x.s.UnnamedBlocksBounded() {
		t.Fatal("no gate without a consensus service")
	}
	return x
}

func (x *followedNet) cert(v uint64, h types.Hash) *hotstuff.QuorumCertificate {
	x.t.Helper()
	return x.com.qc(x.t, x.hs.Profile1ValidatorSet(), v, h, hotstuff.H2V4CommitSigningMessage(x.id, v, h, types.Hash{}))
}

// block is a sealed block of view v on parent; i tells siblings apart.
func (x *followedNet) block(parent block.IBlock, v uint64, i int, qc *hotstuff.QuorumCertificate) *block.Block {
	x.t.Helper()
	extra, err := hotstuff.BuildHeaderExtra(v, qc)
	if err != nil {
		x.t.Fatal(err)
	}
	h := block.CopyHeader(sibling(parent, i).Header().(*block.Header))
	leader := v % 4
	h.Extra, h.Coinbase = extra, x.com.vals[leader].Address
	h.ResetHashCache()
	digest := x.hs.SealHash(h)
	copy(h.Extra[len(h.Extra)-96:], x.com.keys[leader].Sign(digest[:]).Marshal())
	h.ResetHashCache()
	return block.NewBlock(h, nil).(*block.Block)
}

// decide is a Decide of view v for b, as gossip brings it.
func (x *followedNet) decide(v uint64, b *block.Block) {
	x.t.Helper()
	data, err := hotstuff.EncodeH2V4Gossip(hotstuff.H2V4Envelope{Identity: x.id, Message: &hotstuff.ConsensusMsg{
		Type: hotstuff.MsgDecide, Payload: &hotstuff.Decide{View: v, BlockHash: b.Hash(), CommitQC: *x.cert(v, b.Hash())}}})
	if err != nil {
		x.t.Fatal(err)
	}
	if err := x.f.HandleMessage(data); err != nil {
		x.t.Fatal(err)
	}
}

// wanted reports whether b was asked for.
func (x *followedNet) wanted(b *block.Block) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Contains(x.ranges, b.Hash())
}

// A block that came unasked waits for its certificate, whatever its view, and
// runs then without a request. Its siblings do not run.
func TestFollowerBodyBeforeCertificate(t *testing.T) {
	for _, road := range []string{"push", "gossip"} {
		t.Run(road, func(t *testing.T) {
			x := newFollowedNet(t)
			a, b := x.block(boundRoot, 10, 0, nil), x.block(boundRoot, 10, 1, nil)
			roads[road](x.boundNet, a)
			roads[road](x.boundNet, b)
			settle()
			if n := x.c.executed(); n != 0 {
				t.Fatalf("%d blocks executed before a certificate", n)
			}
			x.decide(9, sibling(boundRoot, 5)) // view 10 is the next one now
			settle()
			if n := x.c.executed(); n != 0 {
				t.Fatalf("%d blocks of the next view executed before a certificate", n)
			}
			x.decide(10, b)
			x.wait("the certified block", func() bool { return x.has(b) })
			settle()
			if n := x.c.executed(); n != 1 || x.wanted(b) {
				t.Fatalf("%d executed, asked for a block that was here: %v", n, x.wanted(b))
			}
		})
	}
}

// Every road takes a block whose certificate came first at once. One that
// answers a request takes no other.
func TestFollowerCertificateBeforeBody(t *testing.T) {
	for name, road := range roads {
		t.Run(name, func(t *testing.T) {
			x := newFollowedNet(t)
			b := x.block(boundRoot, 10, 0, nil)
			x.decide(10, b)
			road(x.boundNet, b)
			x.wait("the certified block", func() bool { return x.has(b) })
		})
	}
}

// The parents of a certified block run before it, those that wait here and
// those that have to be fetched.
func TestFollowerRunsAncestors(t *testing.T) {
	for _, here := range []bool{true, false} {
		x := newFollowedNet(t)
		var chain []*block.Block
		var parent block.IBlock = boundRoot
		for v := uint64(10); v < 15; v++ {
			b := x.block(parent, v, 0, nil)
			chain, parent = append(chain, b), b
		}
		x.serve(chain...)
		tip := chain[len(chain)-1]
		if here {
			for _, b := range chain {
				x.gossip(b)
			}
		} else {
			x.gossip(tip)
		}
		settle()
		if n := x.c.executed(); n != 0 {
			t.Fatalf("here %v: %d executed before a certificate", here, n)
		}
		x.decide(14, tip)
		x.wait("the whole chain", func() bool { return x.has(tip) })
		if n := x.c.executed(); n != len(chain) {
			t.Fatalf("here %v: %d executed, want %d", here, n, len(chain))
		}
		if here && len(x.asked) != 0 {
			t.Fatalf("%d blocks asked for that were here", len(x.asked))
		}
	}
}

// Without any Decide the certificates in sealed headers move the node.
func TestFollowerGoesOnByHeaderCertificates(t *testing.T) {
	x := newFollowedNet(t)
	a := x.block(boundRoot, 10, 0, nil)
	b := x.block(a, 11, 0, x.cert(10, a.Hash()))
	x.push(a)
	x.push(b)
	x.wait("the block that a header certifies", func() bool { return x.has(a) })
	settle()
	if x.has(b) {
		t.Fatal("the block of the header ran without a certificate")
	}
}

// A header with a certificate that does not verify names nothing.
func TestFollowerWrongCertificateNamesNothing(t *testing.T) {
	x := newFollowedNet(t)
	a := x.block(boundRoot, 10, 0, nil)
	bad := x.cert(10, types.Hash{9})
	bad.BlockHash = a.Hash()
	x.push(a)
	x.push(x.block(a, 11, 0, bad))
	settle()
	if n := x.c.executed(); n != 0 {
		t.Fatalf("%d blocks executed", n)
	}
	x.decide(10, a)
	x.wait("the certified block", func() bool { return x.has(a) })
}

// A block whose header view is far above the highest certificate is not kept; a
// certificate in its own header raises the bound.
func TestFollowerBoundsHeaderViews(t *testing.T) {
	x := newFollowedNet(t)
	x.decide(10, sibling(boundRoot, 5))
	far, by := x.block(boundRoot, 61, 0, nil), x.block(boundRoot, 140, 1, x.cert(130, types.Hash{9}))
	x.push(far)
	g := x.s.unnamed.Load()
	if g.known(far.Hash()) {
		t.Fatal("a block 51 views ahead is kept")
	}
	// It is asked for, and comes, once a certificate names it.
	x.serve(far)
	x.decide(61, far)
	x.wait("the certified block", func() bool { return x.has(far) })
	x.push(by)
	if !g.known(by.Hash()) {
		t.Fatal("a block near the certificate in its header is not kept")
	}
}

// A copy with a wrong body neither runs nor keeps the true one out, before and
// after the certificate.
func TestFollowerWrongBody(t *testing.T) {
	for name, road := range roads {
		t.Run(name, func(t *testing.T) {
			x := newFollowedNet(t)
			b := x.block(boundRoot, 10, 0, nil)
			if name == "push" || name == "gossip" {
				road(x.boundNet, wrongBody(t, b))
				road(x.boundNet, b)
				x.decide(10, b)
			} else {
				x.decide(10, b)
				road(x.boundNet, wrongBody(t, b))
				settle()
				road(x.boundNet, b)
			}
			x.wait("the true copy", func() bool { return x.has(b) })
			if x.wrongOnes() != 0 || x.s.hasBadBlock(b.Hash()) {
				t.Fatalf("%d wrong copies used, marked bad %v", x.wrongOnes(), x.s.hasBadBlock(b.Hash()))
			}
		})
	}
}

// The commit follows the execution at once, through the notice of the sync
// layer.
func TestFollowerCommitsWhatRan(t *testing.T) {
	x := newFollowedNet(t)
	told := make(chan types.Hash, 8)
	x.s.unnamed.Load().names = tellingNamer{x.f, told}
	b := x.block(boundRoot, 10, 0, nil)
	x.push(b)
	x.decide(10, b)
	select {
	case h := <-told:
		if h != b.Hash() || !x.has(b) {
			t.Fatalf("told of %x, applied %v", h, x.has(b))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notice of the executed block")
	}
}

type tellingNamer struct {
	*hotstuff.DecideFollower
	told chan types.Hash
}

func (n tellingNamer) NotifyBlockApplied(h types.Hash) { n.told <- h }

// p1HarnessChain is a harnessChain of profile 1.
type p1HarnessChain struct{ *harnessChain }

func (p1HarnessChain) Config() *params.ChainConfig {
	return &params.ChainConfig{N42Profile: params.N42Profile1}
}
func (p1HarnessChain) CheckBlockHeader(block.IHeader) error { return nil }

// A node that starts behind the tip, whose peers serve blocks by range only,
// and that hears no Decide reaches the tip by the tip poll. A block in between
// that is stored and not executed does not stop it.
func TestFollowerWithGateCatchesUpByTipPoll(t *testing.T) {
	for _, tip := range []uint64{130, 1500} {
		for _, stored := range []bool{false, true} {
			fx := newFollowerTipFixtureAt(t, tip)
			if stored {
				fx.net.chain.store(fx.all[101])
			}
			fx.net.svc.cfg.chain = p1HarnessChain{fx.net.chain}
			fx.net.svc.SetBlockNamer(fx.follower)
			fx.follower.SetBodyHere(fx.net.svc.BlockBodyHere)
			if !fx.net.svc.UnnamedBlocksBounded() {
				t.Fatal("no gate")
			}
			t.Cleanup(fx.follower.Stop)
			fx.serveTip(fx.tipQC(t, fx.com, tip), tip)
			if !fx.follower.PollTipNow(context.Background()) {
				t.Fatal("no verified tip")
			}
			for end := time.Now().Add(20 * time.Second); fx.net.chain.appliedNumber() != tip; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("applied %d, want %d (stored %v)", fx.net.chain.appliedNumber(), tip, stored)
				}
			}
			fx.follower.PollTipNow(context.Background())
			if fx.commits.last() != fx.all[tip].Hash() || fx.follower.PendingCount() != 0 {
				t.Fatalf("committed %x, %d pending", fx.commits.last(), fx.follower.PendingCount())
			}
		}
	}
}

// A parent that is stored and not applied is executed when its child is
// certified, not before.
func TestFollowerStoredParent(t *testing.T) {
	x := newFollowedNet(t)
	a := x.block(boundRoot, 10, 0, nil)
	b := x.block(a, 11, 0, nil)
	x.c.mu.Lock()
	x.c.stored[a.Hash()], x.c.idle[a.Hash()] = a, true
	x.c.mu.Unlock()
	x.serve(a, b)
	x.s.FetchBlockByHash(b.Hash())
	settle()
	if n := x.c.executed(); n != 0 {
		t.Fatalf("%d executed before the certificate", n)
	}
	x.decide(11, b)
	x.s.fetchMissCache.Purge() // the next request, after its interval
	x.s.FetchBlockByHash(b.Hash())
	x.wait("parent and child", func() bool { return x.c.HasAppliedBlock(a.Hash(), 0) && x.c.HasAppliedBlock(b.Hash(), 0) })
}

// BlockBodyHere knows a body that waits, one that is being imported and none
// that is done.
func TestBlockBodyHere(t *testing.T) {
	x := newFollowedNet(t)
	a := x.block(boundRoot, 10, 0, nil)
	b := x.block(a, 11, 0, nil)
	if x.s.BlockBodyHere(a.Hash()) {
		t.Fatal("here before it came")
	}
	x.gossip(a)
	x.gossip(b)
	hold := make(chan struct{})
	x.c.mu.Lock()
	x.c.hold = hold
	x.c.mu.Unlock()
	if !x.s.BlockBodyHere(a.Hash()) || !x.s.BlockBodyHere(b.Hash()) {
		t.Fatal("a waiting body is not here")
	}
	x.decide(11, b)
	x.wait("the import", func() bool { x.c.mu.Lock(); defer x.c.mu.Unlock(); return x.c.standing == 1 })
	if !x.s.BlockBodyHere(a.Hash()) || !x.s.BlockBodyHere(b.Hash()) {
		t.Fatal("a body on its way to the import is not here")
	}
	close(hold)
	x.wait("both done", func() bool { return x.has(b) && !x.s.BlockBodyHere(a.Hash()) && !x.s.BlockBodyHere(b.Hash()) })
}

// The names of a consensus service hold against a follower's, whichever comes
// first.
func TestServiceNamesHold(t *testing.T) {
	x := newFollowedNet(t)
	x.s.SetBlockImportNotifier(x.n)
	for range 2 {
		if g := x.s.unnamed.Load(); g == nil || g.names != BlockNamer(x.n) || x.s.headerViewGate() != HeaderViewGate(x.n) {
			t.Fatal("the names are not those of the consensus service")
		}
		x.s.SetBlockNamer(x.f)
	}
}

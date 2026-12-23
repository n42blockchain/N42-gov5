// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	comtypes "github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/params"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

const (
	certCommit byte = iota + 1
	certVote
	certWrong
)

func headerExtra(t *testing.T, view uint64, qc *hotstuff.QuorumCertificate) []byte {
	t.Helper()
	extra, err := hotstuff.BuildHeaderExtra(view, qc)
	if err != nil {
		t.Fatal(err)
	}
	return extra
}

// extend builds the blocks above base up to number to. Block n has view n+1
// and the certificate of kind kindFor(n) for block n-2 in its header.
func (fx *followerTipFixture) extend(t *testing.T, base []block.IBlock, to uint64, salt byte, kindFor func(uint64) byte) []block.IBlock {
	t.Helper()
	all := append([]block.IBlock(nil), base...)
	for n := uint64(len(base)); n <= to; n++ {
		var qc *hotstuff.QuorumCertificate
		if kind := byte(0); kindFor != nil {
			if kind = kindFor(n); kind != 0 {
				v, h := n-1, all[n-2].Hash()
				msg := hotstuff.H2V4CommitSigningMessage(fx.identity, v, h, comtypes.Hash{})
				if kind == certVote {
					msg = hotstuff.H2V4VoteSigningMessage(fx.identity, v, h)
				}
				qc = fx.com.qc(t, fx.vs, v, h, msg)
				if kind == certWrong {
					qc.View--
				}
			}
		}
		all = append(all, anchorBlock(all[n-1].Hash(), n, salt, headerExtra(t, n+1, qc)))
	}
	return all[len(base):]
}

// p1HarnessChain is a harnessChain of profile 1. As on a real one its current
// block moves by commits only, and a block 256 or more below the last executed
// one is known as executed only from the last commit down. Inserted again above
// that it is queued, or with authority refused.
type p1HarnessChain struct {
	*harnessChain
	commits *followerCommitChain
}

func (p1HarnessChain) Config() *params.ChainConfig {
	return &params.ChainConfig{N42Profile: params.N42Profile1}
}
func (p1HarnessChain) CheckBlockHeader(block.IHeader) error { return nil }

func (c p1HarnessChain) CurrentBlock() block.IBlock {
	h := c.commits.last()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.known[h]
}

func (c p1HarnessChain) HasAppliedBlock(h comtypes.Hash, n uint64) bool {
	top := c.appliedNumber()
	if n > top || top-n >= 256 && (n > c.headNumber() || top-c.headNumber() >= 256) {
		return false
	}
	return c.harnessChain.HasAppliedBlock(h, n)
}

func (c p1HarnessChain) headNumber() uint64 { return c.CurrentBlock().Number64().Uint64() }

func (c p1HarnessChain) insert(blocks []block.IBlock, authorized bool) (int, error) {
	for i, b := range blocks {
		n := b.Number64().Uint64()
		if n > c.headNumber() && c.harnessChain.HasAppliedBlock(b.Hash(), n) && !c.HasAppliedBlock(b.Hash(), n) {
			if !authorized {
				continue // queued
			}
			return i, errors.New("no undo record for applied block (beyond the undo window)")
		}
		if _, err := c.harnessChain.insert(blocks[i:i+1], authorized); err != nil {
			return i, err
		}
	}
	return len(blocks), nil
}

func (c p1HarnessChain) InsertChain(b []block.IBlock) (int, error) { return c.insert(b, false) }
func (c p1HarnessChain) InsertChainAuthorized(b []block.IBlock) (int, error) {
	return c.insert(b, true)
}

// connect connects the follower to the sync service as the node does.
func (fx *followerTipFixture) connect(t *testing.T) {
	t.Helper()
	fx.commits.committed = append(fx.commits.committed, fx.all[100].Hash())
	fx.net.svc.cfg.chain = p1HarnessChain{fx.net.chain, fx.commits}
	fx.net.svc.SetBlockNamer(fx.follower)
	fx.follower.SetBodyHere(fx.net.svc.BlockBodyHere)
	if !fx.net.svc.UnnamedBlocksBounded() {
		t.Fatal("no gate")
	}
	t.Cleanup(fx.follower.Stop)
}

// serveAll has every peer serve and claim blocks and nothing else.
func (fx *followerTipFixture) serveAll(blocks []block.IBlock) {
	top := &sync_pb.Status{CurrentHeight: utils.ConvertUint256IntToH256(blocks[len(blocks)-1].Number64())}
	for _, p := range fx.peers {
		fx.net.fp.peerStatus.SetChainState(p.id, top)
		p.mu.Lock()
		p.chain = map[uint64]block.IBlock{}
		for _, b := range blocks {
			p.chain[b.Number64().Uint64()] = b
		}
		p.mu.Unlock()
	}
}

// pollUntil polls the tip until done reports true.
func (fx *followerTipFixture) pollUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: applied %d, %d held", what, fx.net.chain.appliedNumber(), fx.net.svc.anchors.tailLen())
		}
		fx.follower.PollTipNow(context.Background())
	}
}

func (fx *followerTipFixture) reachTip(t *testing.T) {
	t.Helper()
	tip := fx.all[len(fx.all)-1].Hash()
	fx.pollUntil(t, "the tip", func() bool { return fx.commits.last() == tip && fx.follower.PendingCount() == 0 })
	fx.net.chain.mu.Lock()
	defer fx.net.chain.mu.Unlock()
	for h, n := range fx.net.chain.perHash {
		if n != 1 {
			t.Fatalf("block %x executed %d times", h[:4], n)
		}
	}
}

// settled waits until no catch-up runs.
func (fx *followerTipFixture) settled(t *testing.T) {
	t.Helper()
	idle := 0
	for end := time.Now().Add(30 * time.Second); idle < 10; time.Sleep(20 * time.Millisecond) {
		if idle++; fx.net.svc.catchUpInProgress.Load() || fx.net.svc.catchUpTarget.Load() != 0 {
			idle = 0
		}
		if time.Now().After(end) {
			t.Fatal("the catch-up does not end")
		}
	}
}

// every gives each k-th block a certificate of the kind.
func every(k uint64, kind byte) func(uint64) byte {
	return func(n uint64) byte {
		if n > 1 && n%k == 0 {
			return kind
		}
		return 0
	}
}

// onBothRoads runs the test with the serial and with the parallel catch-up.
func onBothRoads(t *testing.T, test func(t *testing.T)) {
	for name, on := range map[string]bool{"serial": false, "parallel": true} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(setPipelineForTest(on))
			stall := pipeStallTimeout
			pipeStallTimeout = 500 * time.Millisecond
			t.Cleanup(func() { pipeStallTimeout = stall })
			test(t)
		})
	}
}

// A node that starts behind the tip, whose peers serve blocks by range only,
// and that hears no Decide reaches the tip by the tip poll. A block in between
// that is stored and not executed does not stop it.
func TestFollowerWithGateCatchesUpByTipPoll(t *testing.T) {
	onBothRoads(t, func(t *testing.T) {
		for _, tip := range []uint64{130, 3000} {
			for _, stored := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d stored %v", tip, stored), func(t *testing.T) {
					fx := newFollowerRangeFixture(t, tip, every(10, certCommit))
					if stored {
						fx.net.chain.store(fx.all[101])
					}
					fx.connect(t)
					fx.serveTip(fx.tipQC(t, fx.com, tip), tip)
					// One catch-up brings all of it, also when that takes longer
					// than a parallel one waits for progress.
					fx.net.chain.insertDelay = time.Millisecond / 2
					fx.follower.PollTipNow(context.Background())
					fx.settled(t)
					if n := fx.net.chain.appliedNumber(); n != tip {
						t.Fatalf("applied %d, want %d", n, tip)
					}
					fx.reachTip(t)
					assertNoScores(t, fx.net, fx.peers...)
				})
			}
		}
	})
}

// A catch-up that ended on the way goes on where it ended.
func TestFollowerRangeGoesOn(t *testing.T) {
	onBothRoads(t, func(t *testing.T) {
		fx := newFollowerRangeFixture(t, 1500, every(10, certCommit))
		fx.connect(t)
		fx.serveTip(fx.tipQC(t, fx.com, 1500), 1500)
		fx.serveAll(fx.all[:701])
		fx.follower.PollTipNow(context.Background())
		fx.settled(t)
		if n := fx.net.chain.appliedNumber(); n != 698 {
			t.Fatalf("applied %d, want 698", n)
		}
		for _, p := range fx.peers {
			p.mu.Lock()
			p.ranges = nil
			p.mu.Unlock()
		}
		fx.serveAll(fx.all)
		fx.reachTip(t)
		for _, p := range fx.peers {
			p.mu.Lock()
			for _, r := range p.ranges {
				if r[0] < 698 { // its own head may be asked for
					t.Errorf("asked for %d to %d again", r[0], r[1])
				}
			}
			p.mu.Unlock()
		}
	})
}

// memberVerifier has a consensus service judge the headers as the follower does.
type memberVerifier struct {
	BlockImportNotifier
	syncanchor.Verifier
}

// Blocks of a range that does not lead to the certified block are not executed,
// and the peers that serve it are dealt with as by a member. Good peers bring
// the node to the tip afterwards.
func TestFollowerRangeOffTheCertificate(t *testing.T) {
	onBothRoads(t, func(t *testing.T) {
		for _, tip := range []uint64{130, 1500} {
			for name, kind := range map[string]byte{"no": 0, "vote": certVote, "wrong": certWrong} {
				t.Run(fmt.Sprintf("%d %s certificates", tip, name), func(t *testing.T) {
					fx := newFollowerRangeFixture(t, tip, every(10, certCommit))
					other := fx.extend(t, fx.all[:101], tip, 9, every(10, kind))
					scores := func(run func()) (out []int) {
						fx.serveAll(append(append([]block.IBlock{}, fx.all[:101]...), other...))
						run()
						fx.settled(t)
						if n := fx.net.chain.appliedNumber(); n != 100 || len(fx.net.chain.perHash) != 0 {
							t.Fatalf("applied %d, %d blocks executed", n, len(fx.net.chain.perHash))
						}
						for _, p := range fx.peers {
							out = append(out, min(1, fx.net.badResponses(p)))
						}
						return out
					}
					fx.connect(t)
					fx.serveTip(fx.tipQC(t, fx.com, tip), tip)
					got := scores(func() { fx.follower.PollTipNow(context.Background()) })
					if (slices.Max(got) != 0) != (kind == certWrong) {
						t.Fatalf("peers counted against: %v", got)
					}
					fx.serveAll(fx.all)
					fx.reachTip(t)

					// The same peers and a member.
					chain := newHarnessChain(fx.all[:101]...)
					fx.net = newHarnessNet(t, chain)
					fx.peers = []*harnessPeer{fx.net.addPeer(tip, harnessHonest), fx.net.addPeer(tip, harnessHonest)}
					fx.net.svc.cfg.blockImportNotifier = memberVerifier{&fakeAnchorVerifier{}, fx.follower}
					member := scores(func() { fx.net.svc.CatchUpToCommitted(fx.all[tip].Hash(), tip) })
					if !slices.Equal(got, member) {
						t.Fatalf("peers counted against: %v by the follower, %v by a member", got, member)
					}
				})
			}
		}
	})
}

// Of a range that ends below the certified block only what a certificate in a
// header names is executed. The rest runs when the peers have the target.
func TestFollowerRangeEndsBelowTheCertificate(t *testing.T) {
	onBothRoads(t, func(t *testing.T) {
		for _, c := range []struct {
			kindFor func(uint64) byte
			applied uint64
		}{{nil, 100}, {every(10, certCommit), 118}, {every(10, certVote), 100}} {
			fx := newFollowerRangeFixture(t, 130, c.kindFor)
			fx.connect(t)
			fx.serveAll(fx.all[:121])
			fx.serveTip(fx.tipQC(t, fx.com, 130), 130)
			fx.follower.PollTipNow(context.Background())
			fx.settled(t)
			if n, held := fx.net.chain.appliedNumber(), fx.net.svc.anchors.tailLen(); n != c.applied || held < int(120-n) {
				t.Fatalf("applied %d, want %d; %d held", n, c.applied, held)
			}
			fx.serveAll(fx.all)
			fx.reachTip(t)
			assertNoScores(t, fx.net, fx.peers...)
		}
	})
}

// Headers without certificates: commit_qc/1 anchors what the node holds, far
// below the target.
func TestFollowerRangeAnchoredByCommitQC(t *testing.T) {
	onBothRoads(t, func(t *testing.T) {
		fx := newFollowerRangeFixture(t, 1500, nil)
		fx.connect(t)
		var asked atomic.Int64
		fx.net.svc.commitQCAnchorOverride = func(_ peer.ID, req syncwire.CommitQCRequest) ([]*block.Header, comtypes.Hash, bool) {
			asked.Add(1)
			qc := fx.tipQC(t, fx.com, req.Number)
			ok := VerifyCommitQCWith(fx.net.svc.anchorVerifier(), qc).Verdict == syncanchor.Verified
			return []*block.Header{fx.all[req.Number].Header().(*block.Header)}, qc.BlockHash, ok
		}
		fx.serveTip(fx.tipQC(t, fx.com, 1500), 1500)
		fx.reachTip(t)
		if asked.Load() == 0 {
			t.Fatal("no commit QC asked for")
		}
	})
}

// Certificates of the vote domain in the headers of an honest range anchor
// nothing and count against nobody.
func TestFollowerRangeWithVoteCertificates(t *testing.T) {
	onBothRoads(t, func(t *testing.T) {
		fx := newFollowerRangeFixture(t, 300, func(n uint64) byte {
			switch {
			case n%10 == 0 && n > 1:
				return certCommit
			case n%3 == 0 && n > 1:
				return certVote
			}
			return 0
		})
		fx.connect(t)
		before := refused(anchorReasonPrepareDomain)
		fx.serveAll(fx.all[:300]) // the last header is one of the vote domain
		fx.serveTip(fx.tipQC(t, fx.com, 300), 300)
		fx.follower.PollTipNow(context.Background())
		fx.settled(t)
		if n := fx.net.chain.appliedNumber(); n != 288 || refused(anchorReasonPrepareDomain) == before {
			t.Fatalf("applied %d, want 288; vote certificates seen: %v", n, refused(anchorReasonPrepareDomain) != before)
		}
		fx.serveAll(fx.all)
		fx.reachTip(t)
		assertNoScores(t, fx.net, fx.peers...)
	})
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/peers"
)

// gateNotifier is a notifier with a view per block and one limit for blocks
// nobody asked for.
type gateNotifier struct {
	syncUFakeNotifier
	views map[types.Hash]uint64
	limit uint64
}

func (g *gateNotifier) HeaderView(h block.IHeader) (uint64, bool) {
	v, ok := g.views[h.Hash()]
	return v, ok
}
func (g *gateNotifier) UnaskedViewLimit(block.IHeader) uint64 { return g.limit }

// gateChain adds to harnessChain what the live paths ask.
type gateChain struct{ *harnessChain }

func (c gateChain) HasBlock(h types.Hash, _ uint64) bool {
	b, _ := c.GetBlockByHash(h)
	return b != nil
}
func (c gateChain) AddFutureBlock(block.IBlock) error { return nil }

// gateService is a service over chain with a listening host.
func gateService(t *testing.T, chain gateChain, n BlockImportNotifier) (*Service, *fakeP2P) {
	t.Helper()
	fp := newFakeP2P(t)
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	fp.realHost, fp.self = h, h.ID()
	s := &Service{ctx: context.Background(), cfg: &config{p2p: fp, chain: chain, blockImportNotifier: n}}
	s.rateLimiter = newRateLimiter(fp)
	if err := s.initCaches(); err != nil {
		t.Fatal(err)
	}
	return s, fp
}

// Rule 5e (iii). A block that is refused when pushed is stored when a proposal
// of a high enough view, a certificate or a child names it, and its child then
// goes through.
func TestHeaderViewBoundsWhatIsStored(t *testing.T) {
	base := harnessBase(99)
	parent := harnessBlock(base[len(base)-1].Hash(), 100, 0xaa)
	child := harnessBlock(parent.Hash(), 101, 0xaa)
	const parentView, childView = 200, 210

	server := newHarnessChain(base...)
	server.store(parent)
	server.store(child)
	remote, rp := gateService(t, gateChain{server}, nil)
	topic := p2p.RPCBlockByHashTopicV1 + rp.Encoding().ProtocolSuffix()
	rp.SetStreamHandler(topic, remote.blockByHashStreamHandler)

	start := func(limit uint64) (*Service, gateChain) {
		n := &gateNotifier{views: map[types.Hash]uint64{parent.Hash(): parentView, child.Hash(): childView}, limit: limit}
		chain := gateChain{newHarnessChain(base...)}
		s, fp := gateService(t, chain, n)
		ai := peer.AddrInfo{ID: rp.realHost.ID(), Addrs: rp.realHost.Addrs()}
		if err := fp.realHost.Connect(context.Background(), ai); err != nil {
			t.Fatal(err)
		}
		fp.peerStatus.Add(nil, ai.ID, ai.Addrs[0], network.DirOutbound)
		fp.peerStatus.SetConnectionState(ai.ID, peers.PeerConnected)
		return s, chain
	}
	has := func(c gateChain, b block.IBlock, want bool) {
		t.Helper()
		for end := time.Now().Add(3 * time.Second); want && !c.HasBlock(b.Hash(), 0) && time.Now().Before(end); {
			time.Sleep(5 * time.Millisecond)
		}
		if !want {
			time.Sleep(300 * time.Millisecond)
		}
		if got := c.HasBlock(b.Hash(), 0); got != want {
			t.Fatalf("block %d stored %v, want %v", b.Number64().Uint64(), got, want)
		}
	}
	push := func(s *Service, b block.IBlock) { // as the stream handler does
		s.observeCatchUpBlock(b.Hash(), b.Number64().Uint64())
		s.handlePushedBlock(b.(*block.Block), false)
	}
	gossip := func(s *Service, b block.IBlock) { _ = s.blockSubscriber(context.Background(), b) }

	for name, send := range map[string]func(*Service, block.IBlock){"push": push, "gossip": gossip} {
		t.Run(name, func(t *testing.T) {
			s, c := start(parentView)
			send(s, parent)
			has(c, parent, true)
			s, c = start(parentView - 1)
			send(s, parent)
			has(c, parent, false)
			if s.hasBadBlock(parent.Hash()) {
				t.Fatal("a refused block was marked bad")
			}
			s.FetchProposedBlock(parent.Hash(), parentView) // a proposal names it
			has(c, parent, true)
			s.fetchPassive(child.Hash(), childView, 0)
			has(c, child, true)

			// A CommitQC names it instead: fetched by hash, although the block
			// was seen and its number is known. The range catch-up is kept out.
			s, c = start(parentView - 1)
			s.catchUpInProgress.Store(true)
			send(s, parent)
			has(c, parent, false)
			s.committedTargetLock.Lock()
			_, seen := s.observedBlockNumber[parent.Hash()]
			s.committedTargetLock.Unlock()
			if !seen {
				t.Fatal("the number of a refused block was not noted")
			}
			s.CatchUpToHash(parent.Hash())
			has(c, parent, true)
		})
	}
	t.Run("proposal of a lower view", func(t *testing.T) {
		s, c := start(0)
		s.FetchProposedBlock(parent.Hash(), parentView-1)
		has(c, parent, false)
		s.FetchProposedBlock(parent.Hash(), parentView-1) // held back: the retry interval
		s.FetchBlockByHash(parent.Hash())                 // a certificate names it, at once
		has(c, parent, true)
	})
	// The parent of a fetched block: below the child's view, and a child
	// without a readable view lifts no bound.
	for _, x := range []struct {
		name                  string
		parentView, childView uint64
		limit                 uint64 // for blocks nobody asked for
		fetch                 func(*Service)
		want                  bool
	}{
		{"proposal, parent below", parentView, childView, 0, func(s *Service) { s.FetchProposedBlock(child.Hash(), childView) }, true},
		{"proposal, parent as high", childView, childView, 0, func(s *Service) { s.FetchProposedBlock(child.Hash(), childView) }, false},
		{"proposal, child unreadable", 1 << 60, math.MaxUint64, 0, func(s *Service) { s.FetchProposedBlock(child.Hash(), childView) }, false},
		{"proposal, child of view 0", 1 << 60, 0, childView, func(s *Service) { s.FetchProposedBlock(child.Hash(), childView) }, false},
		{"certificate, child unreadable", childView + 1, math.MaxUint64, childView, func(s *Service) { s.FetchBlockByHash(child.Hash()) }, false},
		{"certificate, child unreadable, parent in the window", childView, math.MaxUint64, childView, func(s *Service) { s.FetchBlockByHash(child.Hash()) }, true},
	} {
		t.Run(x.name, func(t *testing.T) {
			s, c := start(x.limit)
			v := s.cfg.blockImportNotifier.(*gateNotifier).views
			v[parent.Hash()], v[child.Hash()] = x.parentView, x.childView
			x.fetch(s)
			has(c, parent, x.want)
		})
	}
	t.Run("a missing parent", func(t *testing.T) {
		s, c := start(childView)
		push(s, child)
		has(c, parent, true) // 200 < 210
		s, c = start(childView)
		s.cfg.blockImportNotifier.(*gateNotifier).views[parent.Hash()] = childView
		push(s, child)
		has(c, parent, false)
	})
}

// The last vector of "n42-v14-lost-records-late-floor-4": block Q is pulled
// for a PrepareQC, then its parent R. Its last step, a start with a floor, is
// TestLateFloorAfterAPulledChild in internal/consensus/hotstuff.
func TestHeaderViewVectors(t *testing.T) {
	raw, err := os.ReadFile("../consensus/hotstuff/testdata/v14_lost_records_late_floor_4.json")
	if err != nil {
		t.Fatal(err)
	}
	const want = "46337f7175d2dd0a80080010d942a4e22e182b2812d4343de6a393879c4f35b4"
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != want {
		t.Fatalf("vector file sha256 %x, want %s", sum, want)
	}
	var file struct {
		Vectors []struct {
			Name  string `json:"name"`
			Steps []struct {
				Pulls []struct {
					Q      *uint64 `json:"view_of_Q"`
					R      uint64  `json:"view_of_R"`
					Stores bool    `json:"stores_R"`
				} `json:"pulls"`
			} `json:"steps"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	last := file.Vectors[len(file.Vectors)-1]
	if last.Name != "a_child_without_a_view_lifts_no_bound" || len(last.Steps) != 4 || len(last.Steps[2].Pulls) != 4 {
		t.Fatalf("vector %q with %d steps", last.Name, len(last.Steps))
	}
	r := harnessBlock(types.Hash{1}, 100, 0xaa)
	q := harnessBlock(r.Hash(), 101, 0xaa)
	for i, p := range last.Steps[2].Pulls {
		n := &gateNotifier{views: map[types.Hash]uint64{r.Hash(): p.R, q.Hash(): math.MaxUint64}, limit: 10 + 50}
		if p.Q != nil {
			n.views[q.Hash()] = *p.Q
		}
		s := &Service{cfg: &config{blockImportNotifier: n}}
		if got := s.headerViewAtMost("fetch", r, s.parentViewLimit(q, anyView)); got != p.Stores {
			t.Errorf("pull %d: R stored %v, want %v", i, got, p.Stores)
		}
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"slices"
	gosync "sync"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
)

const (
	// maxGaveWayPerPeer is how many hashes of blocks that gave way are kept for
	// one peer, the last ones: a view has at most a few blocks and a certificate
	// for one of them comes within a view or two.
	maxGaveWayPerPeer = 16
	// maxGaveWayMembers and maxGaveWayOthers bound the peers in the table. The
	// members have places of their own.
	maxGaveWayMembers = 128
	maxGaveWayOthers  = 64
)

// gaveWay keeps the hashes of the blocks that came in unasked and were not taken
// for a reason that says nothing against the block: no room, no turn, a view too
// far ahead, a body that isn't the header's. The gate for blocks without a name
// fetches such a block as soon as a certificate or the proposal of a view that
// isn't over names it.
type gaveWay struct {
	mu              gosync.Mutex
	members, others *lru.Cache[peer.ID, []types.Hash]
	proposed        *lru.Cache[types.Hash, *proposedFetch]
}

func (g *gaveWay) add(pid peer.ID, member bool, hash types.Hash) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.members == nil {
		g.members, _ = lru.New[peer.ID, []types.Hash](maxGaveWayMembers)
		g.others, _ = lru.New[peer.ID, []types.Hash](maxGaveWayOthers)
	}
	of := g.others
	if member {
		of = g.members
	}
	had, _ := of.Get(pid)
	if slices.Contains(had, hash) {
		return
	}
	if len(had) >= maxGaveWayPerPeer {
		had = had[1:]
	}
	of.Add(pid, append(slices.Clone(had), hash))
}

// take returns the noted hashes that want accepts and forgets them. want is
// called without the lock.
func (g *gaveWay) take(want func(types.Hash) bool) (out []types.Hash) {
	if g == nil {
		return nil
	}
	seen := make(map[types.Hash]bool)
	for _, h := range g.list() {
		if _, ok := seen[h]; ok {
			continue
		}
		if seen[h] = want(h); seen[h] {
			out = append(out, h)
		}
	}
	if len(out) == 0 {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, of := range []*lru.Cache[peer.ID, []types.Hash]{g.members, g.others} {
		for _, pid := range of.Keys() {
			had, _ := of.Peek(pid)
			left := slices.DeleteFunc(slices.Clone(had), func(h types.Hash) bool { return seen[h] })
			if len(left) == 0 {
				of.Remove(pid)
			} else if len(left) < len(had) {
				of.Add(pid, left)
			}
		}
	}
	return out
}

func (g *gaveWay) list() (out []types.Hash) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.members == nil {
		return nil
	}
	for _, hs := range append(g.members.Values(), g.others.Values()...) {
		out = append(out, hs...)
	}
	return out
}

func (g *gaveWay) empty() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.members == nil || g.members.Len()+g.others.Len() == 0
}

// noteGaveWay notes the hash of a block of pid that gave way. It is fetched when
// a certificate names it, at once if one did already. If its view was judged and
// stands, a proposal does for the latter too (fetchProposed): the engine has asked
// for the block by then.
func (s *Service) noteGaveWay(pid peer.ID, hash types.Hash, viewStands bool) {
	s.gaveWay.add(pid, s.ListedMember(pid), hash)
	g := s.unnamed.Load()
	switch {
	case g == nil:
	case g.names.CertifiedBlock(hash):
		go g.wakeNamed()
	case viewStands && g.names.NamedBlock(hash):
		s.fetchProposed(hash)
	}
}

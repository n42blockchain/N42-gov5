// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"time"

	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/n42blockchain/N42/common/types"
)

const (
	// firstFetchRetry is the wait after the first request for the block of a
	// proposal. It doubles up to fetchMissInterval.
	firstFetchRetry = 250 * time.Millisecond
	// maxProposedFetches bounds the remembered hashes that were fetched for a
	// proposal. A view has one.
	maxProposedFetches = 256
)

// proposedFetch is what is known of the requests for the block of a proposal.
type proposedFetch struct {
	runs bool // gaveWay.mu
	wait time.Duration
	next time.Time // no request before it
	// tooHigh is the highest view of a proposal that the header view was above, 0 if
	// none: there is no block to fetch for it. Of the running fetch only.
	tooHigh uint64
}

// startFetch returns the entry of hash, nil while its fetch runs.
func (g *gaveWay) startFetch(hash types.Hash) *proposedFetch {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.proposed == nil {
		g.proposed, _ = lru.New[types.Hash, *proposedFetch](maxProposedFetches)
	}
	p, ok := g.proposed.Get(hash)
	if !ok {
		p = &proposedFetch{wait: firstFetchRetry}
		g.proposed.Add(hash, p)
	}
	if p.runs {
		return nil
	}
	p.runs = true
	return p
}

func (g *gaveWay) stopFetch(p *proposedFetch) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p.runs = false
}

// fetchNamed fetches a block that was here before it was named.
func (s *Service) fetchNamed(hash types.Hash) {
	if g := s.unnamed.Load(); g != nil && !g.names.CertifiedBlock(hash) {
		if _, ok := g.names.ProposedIn(hash); ok {
			s.fetchProposed(hash)
			return
		}
	}
	s.fetchPassive(hash, anyView, 0)
}

// fetchProposed asks for the block of a proposal until its body is here, the view of
// the proposal is over, or a certificate names the block, which is the ordinary road.
// Every request goes to all connected peers but those that are still sending; the
// rate is that of proposedFetch, for one hash over all calls. The block is taken as
// one the engine asks for: a header view above that of the proposal is refused, and
// ends the requests.
func (s *Service) fetchProposed(hash types.Hash) {
	g := s.unnamed.Load()
	if g == nil {
		return
	}
	p := s.gaveWay.startFetch(hash)
	if p == nil {
		return
	}
	go func() {
		defer s.gaveWay.stopFetch(p)
		var f *bodyFetch
		defer func() {
			if f != nil {
				f.release()
			}
		}()
		for {
			view, ok := g.names.ProposedIn(hash)
			if first, _ := g.names.NearViews(); !ok || first > view || view <= p.tooHigh || g.names.CertifiedBlock(hash) {
				break
			}
			if s.BlockBodyHere(hash) || s.hasBadBlock(hash) {
				return
			}
			if blk, _ := s.cfg.chain.GetBlockByHash(hash); blk != nil {
				return
			}
			before := f
			f = s.joinFetch(hash, roadEngine, fetchWant{maxView: view})
			if before != nil {
				before.release()
			}
			if !time.Now().Before(p.next) {
				if !s.bodies.comes(hash) {
					s.askPeers(f)
				}
				p.next = time.Now().Add(p.wait)
				p.wait = min(2*p.wait, fetchMissInterval)
			}
			select {
			case <-f.ctx.Done():
				if !f.tooHigh() { // the right body came, or the node stops
					return
				}
				p.tooHigh = view
			case <-time.After(time.Until(p.next)):
			}
		}
		// A certificate may still name it.
		s.gaveWay.add("", true, hash)
		if g.names.CertifiedBlock(hash) {
			g.wakeNamed()
		}
	}()
}

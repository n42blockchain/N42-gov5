// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	gosync "sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

const (
	// firstFetchRetry is the wait after the first request for the block of a
	// proposal. It doubles up to fetchMissInterval.
	firstFetchRetry = 250 * time.Millisecond
	// maxProposedFetches bounds the remembered hashes that were fetched for a
	// proposal. A view has one.
	maxProposedFetches = 256
	// lateAskDelay is how much later a peer is asked that began to send the block
	// before and didn't finish.
	lateAskDelay = 300 * time.Millisecond
	// fetchPlaceTime is how long a transfer keeps the place that another one waits
	// for. It doubles for a peer each time it didn't finish (up to
	// maxPlaceDoublings), so that a slow line gets through.
	fetchPlaceTime    = time.Second
	maxPlaceDoublings = 4
	// fetchRoomRetry is how often a transfer that waits for room looks again.
	fetchRoomRetry = 20 * time.Millisecond
)

// proposedFetch is what is known of the requests for the block of a proposal.
type proposedFetch struct {
	runs bool // gaveWay.mu
	wait time.Duration
	next time.Time // no request before it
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
// one the engine asks for: a header view above that of the proposal is refused.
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
		f := newBodyFetch(s.ctx)
		defer f.release()
		for {
			view, ok := g.names.ProposedIn(hash)
			if first, _ := g.names.NearViews(); !ok || first > view || g.names.CertifiedBlock(hash) {
				break
			}
			if s.BlockBodyHere(hash) {
				return
			}
			if blk, _ := s.cfg.chain.GetBlockByHash(hash); blk != nil {
				return
			}
			if !time.Now().Before(p.next) {
				if !s.bodies.comes(hash) {
					s.requestByHash(hash, view, nil, f)
				}
				p.next = time.Now().Add(p.wait)
				p.wait = min(2*p.wait, fetchMissInterval)
			}
			select {
			case <-f.ctx.Done(): // the right body came, or the node stops
				return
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

// bodyFetch is a fetch of one block from several peers, on profile 1. Its methods
// do nothing on nil, which stands for it on other chains.
type bodyFetch struct {
	ctx context.Context
	end context.CancelFunc // the right body is here: the other transfers end

	mu   gosync.Mutex
	refs int
	open map[peer.ID]struct{} // asked, and not done
	late map[peer.ID]int      // how often it began to send the block and didn't finish
	wait int                  // transfers of peers not in late that wait for room
}

// newBodyFetch returns a fetch that lasts until release and the end of its transfers.
func newBodyFetch(ctx context.Context) *bodyFetch {
	f := &bodyFetch{refs: 1, open: make(map[peer.ID]struct{}), late: make(map[peer.ID]int)}
	f.ctx, f.end = context.WithCancel(ctx)
	return f
}

// fetchOf is newBodyFetch on profile 1 and nil elsewhere.
func (s *Service) fetchOf() *bodyFetch {
	if !s.profile1Chain() {
		return nil
	}
	return newBodyFetch(s.ctx)
}

func (f *bodyFetch) release() {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refs--; f.refs == 0 {
		f.end()
	}
}

// ask notes that pid is asked. False: it is still sending.
func (f *bodyFetch) ask(pid peer.ID) bool {
	if f == nil {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, busy := f.open[pid]; busy {
		return false
	}
	f.open[pid] = struct{}{}
	f.refs++
	return true
}

func (f *bodyFetch) answered(pid peer.ID) {
	if f == nil {
		return
	}
	f.mu.Lock()
	delete(f.open, pid)
	f.mu.Unlock()
	f.release()
}

// found ends the other transfers.
func (f *bodyFetch) found() {
	if f != nil {
		f.end()
	}
}

// turn lets the peers go first that didn't fail to finish. False: no need to ask.
func (f *bodyFetch) turn(pid peer.ID) bool {
	if f == nil {
		return true
	}
	f.mu.Lock()
	_, late := f.late[pid]
	f.mu.Unlock()
	if late {
		select {
		case <-f.ctx.Done():
		case <-time.After(lateAskDelay):
		}
	}
	return f.ctx.Err() == nil
}

// context is what the streams of the fetch live in.
func (f *bodyFetch) context(or context.Context) context.Context {
	if f == nil {
		return or
	}
	return f.ctx
}

// chargeFetched counts size bytes of a body that pid sends for f. It waits while the
// other transfers of f hold the room, a peer that didn't finish before behind the
// others, and fails only when f ends.
func (s *Service) chargeFetched(f *bodyFetch, pid peer.ID, hash types.Hash, size uint64, stop func()) (*bodyCharge, error) {
	f.mu.Lock()
	late := f.late[pid]
	if late == 0 {
		f.wait++
	}
	f.mu.Unlock()
	defer func() {
		if late == 0 {
			f.mu.Lock()
			f.wait--
			f.mu.Unlock()
		}
	}()
	c := &bodyCharge{pid: pid, hash: hash, pot: potFetched, fetch: f, stop: stop}
	for {
		f.mu.Lock()
		turn := late == 0 || f.wait == 0
		f.mu.Unlock()
		now := time.Now()
		c.until = now.Add(fetchPlaceTime << min(late, maxPlaceDoublings))
		if turn && s.bodies.takeFetched(c, size, now, s.bodyFacts()) {
			return c, nil
		}
		select {
		case <-f.ctx.Done():
			return nil, f.ctx.Err()
		case <-time.After(fetchRoomRetry):
		}
	}
}

// readFetched reads the block that pid sends for f, or, when f is nil, as on every
// chain. The end of f ends the read. The caller calls done when it is through with
// the block.
func (s *Service) readFetched(stream network.Stream, pid peer.ID, hash types.Hash, f *bodyFetch) (blk *block.Block, done func(), err error) {
	done = func() {}
	if f == nil {
		blk, err = ReadChunkedBlock(stream, s.cfg.p2p, true)
		return blk, done, err
	}
	reset := func() { _ = stream.Reset() }
	stop := context.AfterFunc(f.ctx, reset)
	defer stop()
	var (
		charge  *bodyCharge
		header  *block.Header
		release = func() {}
	)
	blk, _, _, err = readFirstChunkedBlock(stream, s.cfg.p2p, chunkHooks{head: func(head []byte, total uint64) error {
		h, err := peekHeadOfBlock(head, total)
		if err != nil {
			return err
		}
		if h.Hash() != hash {
			return errors.New("not the block that was asked for")
		}
		header = h
		charge, err = s.chargeFetched(f, pid, hash, total, reset)
		SetStreamReadDeadline(stream, respTimeout) // it may have waited
		return err
	}, body: func() error {
		turn, ok := s.bodyWork.enter(f.ctx, bodyTurn{current: s.currentBody(header), member: true})
		if !ok {
			return f.ctx.Err()
		}
		release = turn
		return nil
	}}, nil)
	if c, ok := s.cfg.chain.(blockBodyChecker); ok && err == nil {
		_ = c.CheckBlockBody(blk) // the root stays with blk; the body is judged later
	}
	release()
	if charge != nil {
		done = func() { s.bodyDone(charge) }
	}
	if f.ctx.Err() != nil {
		return nil, done, f.ctx.Err()
	}
	if err != nil && charge != nil {
		f.mu.Lock()
		f.late[pid]++
		f.mu.Unlock()
	}
	return blk, done, err
}

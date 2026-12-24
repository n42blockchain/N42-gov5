// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"slices"
	gosync "sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/log"
)

// On profile 1 there is one fetch by hash for a block, whoever wants it: a peer sends
// it once, and the first right copy ends the transfers of the others.

const (
	// lateAskDelay is how much later a peer is asked that began to send the block
	// before and didn't finish, or sent a wrong body.
	lateAskDelay = 300 * time.Millisecond
	// fetchPlaceTime is how long a transfer keeps the place that another one waits
	// for. It doubles for a peer each time it was late (up to maxPlaceDoublings), so
	// that a slow line gets through. For a peer that wasn't late the transfer of a
	// late one ends at once.
	fetchPlaceTime    = time.Second
	maxPlaceDoublings = 4
	// fetchRoomRetry is how often a transfer that waits for room looks again.
	fetchRoomRetry = 20 * time.Millisecond
	// maxFetchWaiting is how many transfers of one side of a fetch (fetchTurn) wait
	// for room with their streams open; two late ones don't keep out one that isn't.
	// The other peers are set aside and asked again when a transfer of their side
	// ended.
	maxFetchWaiting = 2
	// longFetchWait is the wait for room after which a transfer that breaks off soon
	// says nothing about the peer: it may have ended the answer by then.
	longFetchWait = 5 * time.Second
	// latePeerTime is how long a peer that was late in one fetch goes behind the
	// others in every fetch when room is short, unless it sends a right copy.
	latePeerTime = 5 * time.Minute
	// maxLatePeers bounds the peers that are remembered so.
	maxLatePeers = 1024
)

// fetchRoad says who wants the block of a fetch, and so what becomes of it.
type fetchRoad uint8

const (
	roadHeader  fetchRoad = iota // the committed head rule, which may take it without an import
	roadEngine                   // imported with the right to switch the branch
	roadPassive                  // imported without
	fetchRoads
)

// fetchWant is what one road wants.
type fetchWant struct {
	maxView uint64                  // no header view above it
	take    func(block.IBlock) bool // roadHeader
	depth   int                     // roadPassive
}

// bodyFetches are the running fetches by hash.
type bodyFetches struct {
	mu   gosync.Mutex
	by   map[types.Hash]*bodyFetch
	late latePeers
}

// latePeers remembers the peers that were late, over all fetches. The one that was
// late the longest ago makes room for another.
type latePeers struct {
	once gosync.Once
	at   *lru.Cache[peer.ID, time.Time]
}

func (l *latePeers) table() *lru.Cache[peer.ID, time.Time] {
	l.once.Do(func() { l.at, _ = lru.New[peer.ID, time.Time](maxLatePeers) })
	return l.at
}

func (l *latePeers) add(pid peer.ID, now time.Time) { l.table().Add(pid, now) }

func (l *latePeers) forget(pid peer.ID) { l.table().Remove(pid) }

func (l *latePeers) has(pid peer.ID, now time.Time) bool {
	at, ok := l.table().Peek(pid)
	return ok && now.Sub(at) < latePeerTime
}

// fetchTurn is the turn of a transfer when room is short. A fetch has a place for the
// listed members and one for the other peers, so that neither side waits for the
// other. On its side a late peer goes after those that weren't late.
type fetchTurn struct{ member, late bool }

// bodyFetch is a fetch of one block from several peers.
type bodyFetch struct {
	hash types.Hash
	ctx  context.Context
	end  context.CancelFunc // the transfers end

	mu     gosync.Mutex
	closed bool // no road joins any more
	high   bool // the header view is above what any road takes
	wants  [fetchRoads]*fetchWant
	refs   int
	open   map[peer.ID]struct{} // asked, and not done
	late   map[peer.ID]int      // how often it didn't finish or sent a wrong body
	wait   map[fetchTurn]int    // transfers that wait for room
	spare  []sparePeer          // have the block and found maxFetchWaiting before them
}

type sparePeer struct {
	pid  peer.ID
	turn fetchTurn
}

// newBodyFetch returns a fetch that lasts until release and the end of its transfers.
func newBodyFetch(ctx context.Context, hash types.Hash) *bodyFetch {
	f := &bodyFetch{hash: hash, refs: 1, open: make(map[peer.ID]struct{}), late: make(map[peer.ID]int), wait: make(map[fetchTurn]int)}
	f.ctx, f.end = context.WithCancel(ctx)
	return f
}

// joinFetch returns the fetch of hash and adds what the road wants. The caller
// releases it. It asks nobody.
func (s *Service) joinFetch(hash types.Hash, road fetchRoad, want fetchWant) *bodyFetch {
	s.fetches.mu.Lock()
	defer s.fetches.mu.Unlock()
	f := s.fetches.by[hash]
	if f != nil {
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			f = nil
		} else {
			f.refs++
		}
	}
	if f == nil {
		f = newBodyFetch(s.ctx, hash)
		if s.fetches.by == nil {
			s.fetches.by = make(map[types.Hash]*bodyFetch)
		}
		s.fetches.by[hash] = f
		f.mu.Lock()
		context.AfterFunc(f.ctx, func() {
			s.fetches.mu.Lock()
			defer s.fetches.mu.Unlock()
			if s.fetches.by[hash] == f {
				delete(s.fetches.by, hash)
			}
		})
	}
	defer f.mu.Unlock()
	if had := f.wants[road]; had == nil || had.maxView < want.maxView {
		f.wants[road] = &want
	}
	return f
}

func (f *bodyFetch) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refs--; f.refs == 0 {
		f.closed = true
		f.end()
	}
}

// ask notes that pid is asked. False: it is still sending.
func (f *bodyFetch) ask(pid peer.ID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, busy := f.open[pid]; busy || f.closed {
		return false
	}
	f.spare = slices.DeleteFunc(f.spare, func(p sparePeer) bool { return p.pid == pid })
	f.open[pid] = struct{}{}
	f.refs++
	return true
}

func (f *bodyFetch) answered(pid peer.ID) {
	f.mu.Lock()
	delete(f.open, pid)
	f.mu.Unlock()
	f.release()
}

// found ends the fetch with its right copy, once. It returns what the roads want.
func (f *bodyFetch) found() (wants [fetchRoads]*fetchWant, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return wants, false
	}
	f.closed = true
	f.end()
	return f.wants, true
}

// tooHigh reports whether the fetch ended for the header view of the block.
func (f *bodyFetch) tooHigh() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.high
}

func (f *bodyFetch) markLate(pid peer.ID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.late[pid]++
}

// turn lets the peers go first that weren't late. False: no need to ask.
func (f *bodyFetch) turn(pid peer.ID) bool {
	f.mu.Lock()
	late := f.late[pid] > 0
	f.mu.Unlock()
	if late {
		select {
		case <-f.ctx.Done():
		case <-time.After(lateAskDelay):
		}
	}
	return f.ctx.Err() == nil
}

// setAside notes that pid has the block and there is no place to wait for it.
func (f *bodyFetch) setAside(c *bodyCharge) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spare = append(f.spare, sparePeer{c.pid, c.turn()})
}

// nextSpare returns the one of a side that was set aside first, late ones last.
func (f *bodyFetch) nextSpare(member bool) (pid peer.ID, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, late := range []bool{false, true} {
		i := slices.IndexFunc(f.spare, func(p sparePeer) bool { return p.turn == fetchTurn{member, late} })
		if i >= 0 {
			return f.spare[i].pid, true
		}
	}
	return "", false
}

// waitingBefore is how many transfers wait for room that go before one of turn t.
func (f *bodyFetch) waitingBefore(t fetchTurn) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waitingBeforeLocked(t)
}

func (f *bodyFetch) waitingBeforeLocked(t fetchTurn) int {
	if !t.late {
		return 0
	}
	return f.wait[fetchTurn{member: t.member}]
}

var (
	errFetchWaiting = errors.New("enough transfers wait for room")
	errViewTooHigh  = errors.New("the header view is too high")
)

// checkFetchedView ends f if no road takes a block with the view of h.
func (s *Service) checkFetchedView(f *bodyFetch, h *block.Header) error {
	for {
		f.mu.Lock()
		wants := f.wants
		f.mu.Unlock()
		var view, limit uint64
		for _, w := range wants {
			if w != nil {
				var ok bool
				if view, limit, ok = s.headerViewWithin(h, w.maxView); ok {
					return nil
				}
			}
		}
		f.mu.Lock()
		if !f.closed && f.wants != wants { // a road joined meanwhile
			f.mu.Unlock()
			continue
		}
		first := !f.closed
		if first {
			f.closed, f.high = true, true
			f.end()
		}
		f.mu.Unlock()
		if first {
			s.refuseHeaderView("fetch", h.Number, f.hash, view, limit)
		}
		return errViewTooHigh
	}
}

// chargeFetched counts size bytes of a body that pid sends for f. While the other
// transfers of its side hold the room it waits, behind those that go before it.
// It fails when f ends or enough of them wait; pid is asked again then.
func (s *Service) chargeFetched(f *bodyFetch, pid peer.ID, size uint64, stop func()) (*bodyCharge, error) {
	f.mu.Lock()
	late := f.late[pid]
	f.mu.Unlock()
	c := &bodyCharge{pid: pid, hash: f.hash, pot: potFetched, fetch: f, stop: stop,
		member: s.ListedMember(pid), late: late > 0 || s.fetches.late.has(pid, time.Now())}
	try := func() bool {
		now := time.Now()
		c.until = now.Add(fetchPlaceTime << min(late, maxPlaceDoublings))
		return f.waitingBefore(c.turn()) == 0 && s.bodies.takeFetched(c, size, now, s.bodyFacts())
	}
	if try() {
		return c, nil
	}
	leave, ok := f.waitForRoom(c.turn())
	if !ok {
		f.setAside(c)
		return nil, errFetchWaiting
	}
	defer leave()
	for {
		select {
		case <-f.ctx.Done():
			return nil, f.ctx.Err()
		case <-time.After(fetchRoomRetry):
		}
		if try() {
			return c, nil
		}
	}
}

// waitForRoom counts a transfer that waits until leave. False: enough wait that go
// before it or have its turn.
func (f *bodyFetch) waitForRoom(t fetchTurn) (leave func(), ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waitingBeforeLocked(t)+f.wait[t] >= maxFetchWaiting {
		return nil, false
	}
	f.wait[t]++
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.wait[t]--
	}, true
}

// askPeers asks the connected peers for the block of f but those that are still
// sending it.
func (s *Service) askPeers(f *bodyFetch) {
	pids := s.cfg.p2p.Peers().Connected()
	log.Debug("fetch by hash: requesting block", "hash", f.hash.Hex()[:12], "peers", len(pids))
	for _, pid := range pids {
		s.askPeer(f, pid)
	}
}

func (s *Service) askPeer(f *bodyFetch, pid peer.ID) { s.askInTurn(f, pid, false) }

// askInTurn asks pid for the block of f; spare: in the turn of those set aside. The next
// of them is asked when its transfer ended, and when a spare has nothing to say: its
// turn goes on to the next.
func (s *Service) askInTurn(f *bodyFetch, pid peer.ID, spare bool) {
	if !f.ask(pid) {
		return
	}
	go func() {
		defer f.answered(pid)
		if !f.turn(pid) {
			return
		}
		blk, charge, err := s.readFetched(f, pid)
		if charge != nil {
			defer s.bodyDone(charge)
		}
		if err == nil {
			s.deliverFetched(f, blk)
			return
		}
		// Most peers may not have the block.
		log.Debug("fetch by hash: read failed", "hash", f.hash.Hex()[:12], "peer", pid, "err", err)
		member := s.ListedMember(pid)
		switch {
		case charge != nil:
			s.bodyDone(charge)
			member = charge.member
		case !spare || errors.Is(err, errFetchWaiting):
			return // it had no room that is free now, and no turn
		}
		if next, ok := f.nextSpare(member); ok {
			s.askInTurn(f, next, true)
		}
	}()
}

// readFetched reads the block of f from pid. The end of f ends the read. When it
// returns a charge, with an error or without, the caller ends it.
func (s *Service) readFetched(f *bodyFetch, pid peer.ID) (blk *block.Block, charge *bodyCharge, err error) {
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	protoID := protocol.ID(p2p.RPCBlockByHashTopicV1 + s.cfg.p2p.Encoding().ProtocolSuffix())
	stream, err := s.cfg.p2p.Host().NewStream(ctx, pid, protoID)
	if err != nil {
		return nil, nil, err
	}
	reset := func() { _ = stream.Reset() }
	defer func() {
		if err != nil {
			reset() // the peer has no need to go on
		}
		_ = stream.Close()
	}()
	// No CloseWrite after it: that would end the stream before the answer.
	if _, err := stream.Write(f.hash[:]); err != nil {
		return nil, nil, err
	}
	return s.readFetchedFrom(f, stream, pid, reset)
}

func (s *Service) readFetchedFrom(f *bodyFetch, stream network.Stream, pid peer.ID, reset func()) (blk *block.Block, charge *bodyCharge, err error) {
	stop := context.AfterFunc(f.ctx, reset)
	defer stop()
	var (
		header  *block.Header
		waited  time.Duration
		began   time.Time // it has a place since then
		whole   bool      // all bytes are here
		release = func() {}
	)
	defer func() { release() }()
	blk, _, _, err = readFirstChunkedBlock(stream, s.cfg.p2p, chunkHooks{head: func(head []byte, total uint64) error {
		h, err := peekHeadOfBlock(head, total)
		if err != nil {
			return err
		}
		if h.Hash() != f.hash || h.Number.IsZero() {
			return errors.New("not the block that was asked for")
		}
		if err := s.checkFetchedView(f, h); err != nil {
			return err
		}
		if s.bodies.tooLong(total) {
			return errBodyTooLong
		}
		header = h
		start := time.Now()
		charge, err = s.chargeFetched(f, pid, total, reset)
		began = time.Now()
		waited = began.Sub(start)
		SetStreamReadDeadline(stream, respTimeout) // it may have waited
		return err
	}, body: func() error {
		whole = true
		turn, ok := s.bodyWork.enter(f.ctx, bodyTurn{current: s.currentBody(header), member: true})
		if !ok {
			return f.ctx.Err()
		}
		release = turn
		return nil
	}}, nil)
	held := time.Since(began)
	if err == nil && !s.bodyFits("fetch", blk) { // the root stays with blk
		err = errors.New("the body is not the one the header commits to")
	}
	release()
	if f.ctx.Err() != nil {
		return nil, charge, f.ctx.Err()
	}
	switch {
	case err == nil:
		s.fetches.late.forget(pid)
	case charge == nil:
	case !whole && s.bodies.hasCeded(charge):
		f.setAside(charge) // the one it ended for may not go on
	case whole || waited < longFetchWait || held >= fetchPlaceTime:
		f.markLate(pid)
		s.fetches.late.add(pid, time.Now())
	}
	return blk, charge, err
}

// deliverFetched gives the right copy to the roads that want it, the first copy only.
// An import with the right to switch the branch does for the others too.
func (s *Service) deliverFetched(f *bodyFetch, blk *block.Block) {
	wants, first := f.found()
	if !first {
		return
	}
	for i, w := range wants {
		if w != nil {
			if _, _, ok := s.headerViewWithin(blk.Header(), w.maxView); !ok {
				wants[i] = nil
			}
		}
	}
	engine, passive := wants[roadEngine], wants[roadPassive]
	if w := wants[roadHeader]; w != nil && !w.take(blk) && engine == nil {
		engine = w
	}
	switch {
	case engine != nil:
		if _, busy := s.fetchAligning.LoadOrStore(f.hash, struct{}{}); busy {
			return
		}
		defer s.fetchAligning.Delete(f.hash)
		s.observeCatchUpBlock(f.hash, blk.Number64().Uint64())
		s.alignAndImport(blk, engine.maxView)
	case passive != nil:
		if _, busy := s.passiveImporting.LoadOrStore(f.hash, struct{}{}); busy {
			return
		}
		defer s.passiveImporting.Delete(f.hash)
		s.observeCatchUpBlock(f.hash, blk.Number64().Uint64())
		s.importPassive(blk, passive.maxView, passive.depth)
	}
}

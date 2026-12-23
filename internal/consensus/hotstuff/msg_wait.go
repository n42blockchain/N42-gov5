// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/log"
)

const (
	// waitConfigured and waitStrangers are how many consensus messages of one
	// configured peer, and of all other peers together, may be on their way
	// through the checks, and how many more may be held (takeConsensusMessage).
	waitConfigured = 128
	waitStrangers  = 64
	// consensusValidatorConcurrency is the router's own limit for the topic.
	// Above it the router drops a message AFTER noting it as seen, so it must
	// lie above everything the lines and the router's queue can hold.
	consensusValidatorConcurrency = 4096
	// heldBytes bounds what one line holds.
	heldBytes = 8 << 20
	// falseBytesMax bounds the memory of false messages (checkBudget.lies).
	falseBytesMax = 4096
	// passWindow: the router may be given a line's limit in each window. A
	// message counts as on its way only when its check begins, and one RPC can
	// bring a thousand before that.
	passWindow = 50 * time.Millisecond
	// shedLogEvery bounds the ERROR line about a configured peer at its limit.
	shedLogEvery = time.Minute
)

// checkLine is the road of one bucket's messages through the checks.
//
// Messages of a peer within its budget go through the router and are checked
// at once. Those of a peer in debt are taken out before the router notes them
// as seen, and held: an honest peer's copy of the same bytes counts at once.
// The held ones are checked one by one as the debt is paid off, the newest
// first, since a consensus message is worth most when it is new; the oldest
// gives way when the line is full. Direct streams and requests wait in enter;
// nothing remembers those as seen.
type checkLine struct {
	inside  atomic.Int64
	turn    chan struct{} // held by the one message that is checked while the bucket is in debt
	shed    atomic.Uint64
	lastLog atomic.Int64

	mu       sync.Mutex
	held     []heldMessage // oldest first
	bytes    int
	more     chan struct{} // something is held
	window   time.Time
	inWindow int64
}

// heldMessage is a gossip message the router does not know of.
type heldMessage struct {
	from peer.ID
	data []byte
}

func newCheckLine() *checkLine {
	return &checkLine{turn: make(chan struct{}, 1), more: make(chan struct{}, 1)}
}

// mayPass counts a message that goes to the router now.
func (l *checkLine) mayPass(limit int64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.window) >= passWindow {
		l.window, l.inWindow = now, 0
	}
	if l.inside.Load() >= limit || l.inWindow >= limit {
		return false
	}
	l.inWindow++
	return true
}

// hold keeps m and returns how many old ones gave way.
func (l *checkLine) hold(m heldMessage, limit int64) (dropped uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held = append(l.held, m)
	l.bytes += len(m.data)
	for int64(len(l.held)) > limit || l.bytes > heldBytes && len(l.held) > 1 {
		l.bytes -= len(l.held[0].data)
		l.held = slices.Delete(l.held, 0, 1)
		dropped++
	}
	select {
	case l.more <- struct{}{}:
	default:
	}
	return dropped
}

func (l *checkLine) newest() (m heldMessage, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.held) - 1
	if n < 0 {
		return m, false
	}
	m, l.held[n] = l.held[n], heldMessage{}
	l.held = l.held[:n]
	l.bytes -= len(m.data)
	return m, true
}

// line returns from's line and its limit. The map does not change after the
// budget was made.
func (b *checkBudget) line(from peer.ID) (l *checkLine, limit int64, configured bool) {
	if l := b.lines[from]; l != nil {
		return l, waitConfigured, true
	}
	return b.strangerLine, waitStrangers, false
}

// enter waits until a message of from may be checked. A peer that is within
// its budget never waits. One in debt is served one message at a time, each
// after the time its failed checks have cost, so that a crowd of waiting
// messages cannot fail together. leave must be called after the check. ok is
// false when ctx ended first.
func (b *checkBudget) enter(ctx context.Context, from peer.ID) (leave func(), ok bool) {
	if b == nil {
		return func() {}, true
	}
	l, _, _ := b.line(from)
	l.inside.Add(1)
	if b.due(from, time.Now()) == 0 {
		return func() { l.inside.Add(-1) }, true
	}
	select {
	case l.turn <- struct{}{}:
	case <-ctx.Done():
		l.inside.Add(-1)
		return nil, false
	}
	leave = func() {
		<-l.turn
		l.inside.Add(-1)
	}
	for {
		d := b.due(from, time.Now())
		if d == 0 {
			return leave, true
		}
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			leave()
			return nil, false
		}
	}
}

// began counts a message of from whose check begins at once.
func (b *checkBudget) began(from peer.ID) (leave func()) {
	if b == nil {
		return func() {}
	}
	l, _, _ := b.line(from)
	l.inside.Add(1)
	return func() { l.inside.Add(-1) }
}

// full reports whether new messages of from on a direct road must be refused,
// and notes it.
func (b *checkBudget) full(from peer.ID) bool {
	if b == nil {
		return false
	}
	l, limit, configured := b.line(from)
	if l.inside.Load() < limit {
		return false
	}
	l.noteShed(1, from, limit, configured)
	return true
}

func (l *checkLine) noteShed(dropped uint64, from peer.ID, limit int64, configured bool) {
	n := l.shed.Add(dropped)
	if !configured {
		return
	}
	now := time.Now().UnixNano()
	if last := l.lastLog.Load(); now-last >= int64(shedLogEvery) && l.lastLog.CompareAndSwap(last, now) {
		log.Error("ALARM hotstuff: a configured peer sends more false consensus messages than this node can check; "+
			"some of its messages are dropped, copies from other peers still count",
			"peer", from, "waiting", limit, "dropped", n)
	}
}

// takeConsensusMessage is asked by the p2p layer for every consensus message
// before the router notes it as seen. True: the router must not have it; it is
// held here until its peer has paid for its failed checks. It runs on the
// router's only loop and does nothing but counting and an append.
func (s *Service) takeConsensusMessage(from peer.ID, data []byte) bool {
	b := s.checkCost
	if b == nil {
		return false
	}
	l, limit, configured := b.line(from)
	now := time.Now()
	if b.due(from, now) == 0 && l.mayPass(limit, now) {
		return false
	}
	if dropped := l.hold(heldMessage{from, data}, limit); dropped > 0 {
		l.noteShed(dropped, from, limit, configured)
	}
	return true
}

// startHeldLoops serves the held messages of every line.
func (s *Service) startHeldLoops(topic string, enc encoder.NetworkEncoding) {
	if s.checkCost == nil {
		return
	}
	serve := func(l *checkLine, bucket peer.ID) {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.heldLoop(l, bucket, topic, enc)
		}()
	}
	serve(s.checkCost.strangerLine, "")
	for id, l := range s.checkCost.lines {
		serve(l, id)
	}
}

func (s *Service) heldLoop(l *checkLine, bucket peer.ID, topic string, enc encoder.NetworkEncoding) {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-l.more:
		}
		for {
			leave, ok := s.checkCost.enter(s.ctx, bucket)
			if !ok {
				return
			}
			m, ok := l.newest()
			if ok {
				s.judgeHeld(m, topic, enc)
			}
			leave()
			if !ok {
				break
			}
		}
	}
}

// judgeHeld does for a held message what the topic validator does for others.
// A good one is given to the router as a message of this node with the same
// bytes, so with the same id: a copy that comes later is a repeat to it.
func (s *Service) judgeHeld(m heldMessage, topic string, enc encoder.NetworkEncoding) {
	ce := s.consensusEngine()
	if ce == nil {
		return
	}
	// The router remembers no held message, so the same false bytes come again
	// from every relay in debt.
	name := goodKey(falseBytes, m.data)
	if s.checkCost.lies.has(name) {
		return
	}
	msg, stage, err := s.decodeConsensusWire(enc, m.data)
	if err == nil {
		stage, err = "fields", checkConsensusMsgFields(msg, ce.p1SetHint.Load())
	}
	if err == nil {
		err = checkConsensusMsgJustify(msg)
	}
	if err != nil {
		s.noteDecodeFailure(stage, "gossip-held", err)
		return
	}
	give, forward, err := s.judgeAged(ce, msg, m.from)
	if err != nil {
		s.checkCost.lies.add(name)
		s.noteDecodeFailure("signature", "gossip-held", err)
		return
	}
	if give {
		_ = s.processConsensusMsg(msg, m.from, time.Time{}, time.Time{}, "gossip")
	}
	if forward && s.p2p != nil {
		s.wg.Add(1)
		go func() { // it waits when the topic has no peers
			defer s.wg.Done()
			ctx, cancel := context.WithTimeout(s.ctx, time.Second)
			defer cancel()
			if err := s.p2p.PublishToTopic(ctx, topic, m.data, pubsub.WithValidatorData(&decodedGossip{msg: msg, deliveredByRPC: true})); err != nil {
				log.Debug("hotstuff: held message not passed on", "from", m.from, "err", err)
			}
		}()
	}
}

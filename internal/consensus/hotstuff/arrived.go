// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The end of an abstention (abstain.go) takes in every message that has arrived.
//
// A message can wait outside the engine: in a far slot (msg_far.go), in the line
// of a peer in debt (msg_wait.go), in the router's queue, or on its way through
// the checks and the channels behind them. When a commit above the floor asks for
// the end, a mark is set: all that waits at that moment is listed. What can show
// this member something new is checked at once and given to the engine; then the
// engine tries the end. What comes after the mark is not waited for. If the list
// cannot be checked in arrivedCheckTime the member goes on abstaining, and the
// next try sets a new mark. All that waits stays in its place for that.
//
// Every place is counted per sender: a configured peer has its own, all others
// share one. A sender that fills its places loses its own messages only. A message
// that a place shared by all has no room for goes to its sender's part of the list.
//
// A message is decoded anew for this. It keeps its place, and its turn comes as
// always: the engine knows it then. Only what is false leaves the list.

package hotstuff

import (
	"cmp"
	"container/list"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

const (
	// arrivedCheckTime and arrivedCheckers bound the work for one mark: some
	// 25,000 checks on free cores. If that is not enough the next mark goes on:
	// what one mark found false is not checked again.
	arrivedCheckTime = 10 * time.Second
	arrivedCheckers  = 4
	// arrivedRetry is the pause after a mark that was not finished.
	arrivedRetry = time.Second
	// arrivedListed and heldBytes bound the list of one sender, the oldest gives
	// way. An entry stays until its message was judged, or the abstention ends.
	arrivedListed = 2048
	// arrivedNames bounds the names kept of messages looked at.
	arrivedNames = 32768
)

// arrivals lists the messages between their arrival and the engine that no slot
// or line holds. Only an abstaining member keeps the list. A nil one lists
// nothing: a Service put together by hand has none.
//
// A message is listed as it comes and taken off when it has been judged. One that a
// road gives up without that stays listed for the mark, whatever the reason. No
// decision about it rests on what another sender brought, but for a verdict on the
// very same bytes, read in the same way.
type arrivals struct {
	off  atomic.Bool
	self ValidatorIndex // set before the first message can come, as rule is
	rule EnterRule
	// losses counts the new rounds of view reports that each sender's lost messages
	// have cost (lostUnchecked).
	lossMu sync.Mutex
	losses map[peer.ID]int

	budget *checkBudget // whose peers have a list of their own
	falses *goodChecks  // the bytes a mark found false, wholly or in a certificate
	looked *goodChecks  // the bytes that were judged, and given to the engine if it needs them

	mu sync.Mutex
	on map[peer.ID]*arrivedFrom
}

// arrivedFrom is the list of one sender, oldest first.
type arrivedFrom struct {
	list  list.List // of arrival
	bytes int
}

// arrival is a message that waits, as it came.
type arrival struct {
	from peer.ID
	via  string // its road, as processConsensusMsg takes it; empty: gossip
	data []byte
	held bool // no road of its own checks it now: this check may charge it

	// answer takes in the answer to an own request, instead of a message.
	answer func()

	on *listing // its place, nil in a line
}

// name stands for the bytes and the way they are decoded: the bytes of a true
// request are no gossip message.
func (m arrival) name() [32]byte {
	if m.via == viaRequest {
		return goodKey(falseRequest, m.data)
	}
	return goodKey(falseBytes, m.data)
}

// listing is the place of a message in the list. A nil one is no place.
type listing struct {
	a *arrivals
	l *arrivedFrom
	e *list.Element
}

// off takes the message off the list.
func (x *listing) off() {
	if x == nil {
		return
	}
	x.a.mu.Lock()
	defer x.a.mu.Unlock()
	x.l.remove(x.e)
}

// done is off for a message that was judged: another copy is not listed.
func (x *listing) done() {
	if x == nil {
		return
	}
	x.a.mu.Lock()
	m, ok := x.e.Value.(arrival)
	x.a.mu.Unlock()
	if ok && m.data != nil && x.a.watching() {
		x.a.looked.add(m.name())
	}
	x.off()
}

// stays is called instead of done by a road that ends without a judgement.
func (x *listing) stays() {
	if x == nil {
		return
	}
	x.a.mu.Lock()
	defer x.a.mu.Unlock()
	if m, ok := x.e.Value.(arrival); ok {
		m.held = true
		x.e.Value = m
	}
}

// newArrivals makes the list for the lines of b.
func newArrivals(b *checkBudget) *arrivals {
	a := &arrivals{on: make(map[peer.ID]*arrivedFrom), self: NonMemberIndex, falses: newGoodChecks(), looked: newGoodChecks(),
		losses: make(map[peer.ID]int)}
	a.falses.limit, a.looked.limit = arrivedNames, arrivedNames
	a.watch(b)
	return a
}

// watch lets the lines of b hand their messages over to a before they let go of
// them, so that none is missed in between.
func (a *arrivals) watch(b *checkBudget) {
	if a == nil || b == nil {
		return
	}
	a.budget = b
	b.strangerLine.arrived = a
	for _, l := range b.lines {
		l.arrived = a
	}
}

func (a *arrivals) watching() bool { return a != nil && !a.off.Load() }

// stop ends the listing and forgets the list, the names, and the copies that the
// lines keep of the router's messages.
func (a *arrivals) stop() {
	if a == nil {
		return
	}
	a.off.Store(true)
	if b := a.budget; b != nil {
		b.strangerLine.forgetRouted()
		for _, l := range b.lines {
			l.forgetRouted()
		}
	}
	a.falses.forget()
	a.looked.forget()
	a.mu.Lock()
	defer a.mu.Unlock()
	clear(a.on)
}

// sender returns whose list a message of from is in; all strangers share one.
func (a *arrivals) sender(from peer.ID) peer.ID {
	if a.budget != nil && a.budget.lines[from] != nil {
		return from
	}
	return ""
}

// add lists a message. Nil: nothing is listed now.
func (a *arrivals) add(m arrival) *listing {
	if !a.watching() {
		return nil
	}
	sender := a.sender(m.from)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.watching() {
		return nil
	}
	l := a.on[sender]
	if l == nil {
		l = &arrivedFrom{}
		a.on[sender] = l
	}
	m.on = &listing{a: a, l: l}
	m.on.e = l.list.PushBack(m)
	l.bytes += len(m.data)
	for l.list.Len() > arrivedListed || l.bytes > heldBytes && l.list.Len() > 1 {
		l.remove(l.list.Front())
	}
	return m.on
}

// remove takes e off, once.
func (l *arrivedFrom) remove(e *list.Element) {
	if e.Value == nil {
		return
	}
	l.bytes -= len(l.list.Remove(e).(arrival).data)
	e.Value = nil
}

// addAnswer lists the answer of a peer until done is called; take does with it
// what its own road does.
func (a *arrivals) addAnswer(from peer.ID, take func()) (done func()) {
	return a.add(arrival{from: from, answer: take}).done
}

// pushedOut keeps a message that a line has no more room for as a copy, unless it
// was judged: the router may still have it, or may have dropped it, for want of room
// or because another peer brought the same bytes.
func (a *arrivals) pushedOut(m heldMessage) {
	c := arrival{from: m.from, data: m.data, held: true}
	if a.looked.has(c.name()) {
		return
	}
	a.add(c)
}

func (a *arrivals) listed() []arrival {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []arrival
	for _, l := range a.on {
		for e := l.list.Front(); e != nil; e = e.Next() {
			out = append(out, e.Value.(arrival))
		}
	}
	return out
}

// arrivedByNow lists everything that waits outside the engine. A message moves from
// a line to the list before it leaves the line, so none is missed in this order.
func (s *Service) arrivedByNow() []arrival {
	var out []arrival
	if b := s.checkCost; b != nil {
		out = b.strangerLine.waiting(out)
		for _, l := range b.lines {
			out = l.waiting(out)
		}
	}
	return append(out, s.arrived.listed()...)
}

// shownBy returns the highest view that a certificate of msg is of or leads to,
// and the highest view of a QC in it, both as claimed.
func shownBy(msg *ConsensusMsg, rule EnterRule) (enter, qc ViewNumber) {
	noteQC := func(c *QuorumCertificate) {
		if c != nil && c.View > 0 && certViewValid(c.View) {
			enter, qc = max(enter, rule.Enter(ViewReportKindQCVote, c.View)), max(qc, c.View)
		}
	}
	noteTC := func(c *TimeoutCertificate) {
		if c != nil && c.View > 0 && certViewValid(c.View) && certViewValid(c.HighQC.View) {
			enter, qc = max(enter, c.View, rule.EnterTC(c.View, c.HighQC.View)), max(qc, c.HighQC.View)
		}
	}
	noteQC(extractQCFromMessage(msg))
	noteTC(extractHighTCFromMessage(msg))
	switch p := msg.Payload.(type) {
	case *Proposal:
		noteQC(p.PrepareQC)
	case *NewViewMsg:
		noteTC(&p.TimeoutCert)
	}
	return enter, qc
}

// takeInArrived checks the messages that have arrived and gives the engine those
// that are good and show it something: a certificate above what it knows, or a
// message this member signed itself. A view that another member only claims shows
// nothing. It returns the highest view the certificates show; ok is false when
// the time was not enough.
func (s *Service) takeInArrived(ctx context.Context, ce *ConsensusEngine, list []arrival) (shown ViewNumber, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, arrivedCheckTime)
	defer cancel()
	knownView, knownQC, rule := ce.knownToAbstention()

	type candidate struct {
		arrival
		msg       *ConsensusMsg
		own       bool // checked whatever it claims
		enter, qc ViewNumber
	}
	var todo []candidate
	// Equal bytes of one road are checked once, whoever brought them.
	seen := make(map[[32]byte]struct{})
	for _, m := range list {
		if ctx.Err() != nil {
			return 0, false
		}
		if m.answer != nil {
			todo = append(todo, candidate{arrival: m, own: true})
			continue
		}
		name := m.name()
		if s.arrived.falses.has(name) {
			m.on.off()
			continue
		}
		if _, twice := seen[name]; twice {
			continue
		}
		seen[name] = struct{}{}
		msg := s.decodeArrived(ce, m)
		if msg == nil {
			m.on.off()
			continue
		}
		c := candidate{arrival: m, msg: msg}
		i, signed := messageSenderIndex(msg)
		c.own = signed && i == s.arrived.self
		if c.enter, c.qc = shownBy(msg, rule); c.own || c.enter > knownView || c.qc > knownQC {
			todo = append(todo, c)
		}
	}
	// The highest first: a good one settles most of the others.
	slices.SortFunc(todo, func(a, b candidate) int {
		switch {
		case a.enter > b.enter:
			return -1
		case a.enter < b.enter:
			return 1
		}
		return 0
	})

	var (
		mu   sync.Mutex
		next int
		wg   sync.WaitGroup
	)
	take := func() (c candidate, more bool) {
		mu.Lock()
		defer mu.Unlock()
		for ; next < len(todo) && ctx.Err() == nil; next++ {
			if c = todo[next]; c.own || c.enter > knownView || c.qc > knownQC {
				next++
				return c, true
			}
		}
		return c, false
	}
	for range min(arrivedCheckers, len(todo)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				c, more := take()
				if !more {
					return
				}
				if c.answer != nil {
					c.answer()
					continue
				}
				if !s.takeInOne(ce, c.arrival, c.msg) {
					continue
				}
				enter, qc := shownBy(c.msg, rule) // without what was taken off
				mu.Lock()
				shown = max(shown, enter)
				knownView, knownQC = max(knownView, enter), max(knownQC, qc)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return shown, next >= len(todo)
}

// takeInOne checks one message and gives it to the engine; good is false when it
// is not true. A message in debt was not looked at before and pays here; another
// one pays on its own road.
func (s *Service) takeInOne(ce *ConsensusEngine, m arrival, msg *ConsensusMsg) (good bool) {
	own := s.noteOwnSigned(ce, msg, "")
	start := time.Now()
	known, v := ce.checkMessageEarly(msg)
	if m.held && v.failed() {
		now := time.Now()
		s.checkCost.failed(m.from, now.Sub(start), now)
	}
	if !known {
		s.lostUnchecked(ce, m.from) // not on profile 1
		return false
	}
	if own != nil || v.failed() {
		s.arrived.falses.add(m.name())
		defer m.on.off()
	}
	if own != nil || v.refuse != nil {
		if m.held {
			s.checkCost.lies.add(m.name())
		}
		return false
	}
	// An error here is the engine's own verdict on a true message.
	_ = s.processConsensusMsg(msg, m.from, time.Time{}, time.Time{}, cmp.Or(m.via, "gossip"))
	return true
}

// decodeArrived decodes a message that waits as it came. Nil: it is refused
// without a look at its signature.
func (s *Service) decodeArrived(ce *ConsensusEngine, m arrival) *ConsensusMsg {
	var msg *ConsensusMsg
	var err error
	switch {
	case m.via == viaRequest:
		msg, err = s.decodeRequest(m.data)
	case s.p2p == nil || s.checkCost.lies.has(m.name()):
		return nil
	default:
		msg, _, err = s.decodeConsensusWire(s.p2p.Encoding(), m.data)
	}
	if err != nil || checkConsensusMsgFields(msg, ce.p1SetHint.Load()) != nil || checkConsensusMsgJustify(msg) != nil {
		return nil
	}
	return msg
}

// decodeRequest decodes the envelope of a request, which may carry a Timeout only.
func (s *Service) decodeRequest(envelope []byte) (*ConsensusMsg, error) {
	if s.h2V4Identity == nil {
		return nil, errConsensusField
	}
	env, err := DecodeH2V4Envelope(envelope, *s.h2V4Identity)
	if err != nil {
		return nil, err
	}
	if env.Message.Type != MsgTimeout || env.ChangesHash != (types.Hash{}) {
		return nil, errConsensusField
	}
	return env.Message, checkConsensusMsgCertViews(env.Message)
}

// noteShown shows the engine of an abstaining member the views of the
// certificates in a message that was checked. The engine itself may have no use
// for the message.
func (s *Service) noteShown(ce *ConsensusEngine, msg *ConsensusMsg) {
	if s.showsMore(ce, msg) {
		enter, _ := shownBy(msg, s.arrived.rule)
		ce.noteShown(enter)
	}
}

// showsMore reports whether a certificate in msg claims to lead an abstaining
// member above its view. Such a message is checked however old it is.
func (s *Service) showsMore(ce *ConsensusEngine, msg *ConsensusMsg) bool {
	if !s.arrived.watching() {
		return false
	}
	enter, _ := shownBy(msg, s.arrived.rule)
	return enter > ViewNumber(ce.viewHint.Load())
}

// noteOwnSigned shows the engine of an abstaining member a message with the
// member's own signature, before its age or a full slot can drop it: it is from
// before the loss of the record. It costs a check only when the message names
// this member. The error means that the signature is false; from, if set, pays.
func (s *Service) noteOwnSigned(ce *ConsensusEngine, msg *ConsensusMsg, from peer.ID) error {
	if !s.namesSelf(msg) {
		return nil
	}
	start := time.Now()
	known, err := ce.verifySenderEarly(msg)
	if err != nil {
		if now := time.Now(); from != "" {
			s.checkCost.failed(from, now.Sub(start), now)
		}
		return err
	}
	if known {
		ce.noteOwnSigned(msg)
	}
	return nil
}

// namesSelf reports whether an abstaining member is named as the sender of msg.
func (s *Service) namesSelf(msg *ConsensusMsg) bool {
	if !s.arrived.watching() {
		return false
	}
	i, ok := messageSenderIndex(msg)
	return ok && i == s.arrived.self
}

// lossRounds is how many new rounds the lost messages of one sender may cost.
const lossRounds = 3

// lostUnchecked is for a place that has to drop a message within its sender's budget
// without a check while this member abstains. The list takes every message, so no
// road needs it now; the mark calls it for a message it cannot check, which does not
// happen on profile 1. What the message shows is not known: the member drops the
// floor it collected and goes on abstaining until a new round of view reports, begun
// after the loss, gives one. One sender can cause lossRounds of them, all strangers
// together as many.
func (s *Service) lostUnchecked(ce *ConsensusEngine, from peer.ID) {
	a := s.arrived
	if !a.watching() || s.ctx.Err() != nil {
		return
	}
	a.lossMu.Lock()
	defer a.lossMu.Unlock()
	sender := a.sender(from)
	if a.losses[sender] >= lossRounds || !ce.dropCollectedFloor() {
		return
	}
	a.losses[sender]++
	log.Error("ALARM hotstuff: a consensus message was dropped without a check while this member abstains; it collects a new vote floor",
		"from", from, "times", a.losses[sender], "limit", lossRounds)
}

// guardAbstentionEnd makes the end of an abstention wait for the messages that
// have arrived. Start calls it on every profile-1 node before a message can come.
func (s *Service) guardAbstentionEnd(ce *ConsensusEngine) {
	if ce.p1SetHint.Load() == nil {
		s.arrived.stop()
		return
	}
	if s.arrived == nil {
		s.arrived = newArrivals(s.checkCost)
	}
	s.arrived.self, s.arrived.rule = ce.MyIndex(), ce.EnterRule()
	asked := make(chan struct{}, 1)
	ce.setAbstentionGate(func() {
		select {
		case asked <- struct{}{}:
		default:
		}
	})
	if _, pending := ce.VoteFloor(); !pending {
		s.arrived.stop()
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.arrived.stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-asked:
			}
			start, list := time.Now(), s.arrivedByNow()
			shown, ok := s.takeInArrived(s.ctx, ce, list)
			if !ok {
				if s.ctx.Err() != nil {
					return
				}
				log.Warn("hotstuff: the messages that have arrived are not all checked, still abstaining",
					"messages", len(list), "took", time.Since(start))
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(arrivedRetry):
				}
			}
			ce.answerAbstentionGate(ok, shown)
			if _, pending := ce.VoteFloor(); !pending {
				return
			}
		}
	}()
}

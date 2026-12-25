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
// A message that names this member's own key can show that a floor from the operator is
// wrong. Where a line or the list has no more room for one, it goes to a place of the
// peer that brought it, which only that peer can fill. It is checked there soon, as far as
// that peer's budget goes, and first at a mark. One that has no room there either is dropped
// with a warning. That hides no copy of another peer: a line holds all such messages from
// gossip, so the router has not noted them. Should it have noted one all the same, for
// instance before this member began to wait, the drop costs the floor, since the others may
// have been told not to send theirs. So does one from the place that many peers share.
//
// A message is decoded anew for this. It keeps its place, and its turn comes as
// always: the engine knows it then. Only what is false leaves the list.

package hotstuff

import (
	"cmp"
	"container/list"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/snappy"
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
	// ownListed and ownBytes bound the place of one peer for messages that name this
	// member's key. ownStrangers peers that are not configured have one each, the
	// others share one.
	ownListed    = 128
	ownBytes     = 1 << 20
	ownStrangers = 64
	// ownChecks is how many messages in the place of one peer are checked in a second,
	// beside the time that its false ones may cost (checkBudget). ownCheckWait is the
	// pause while no place may be served.
	ownChecks    = 256
	ownCheckWait = 20 * time.Millisecond
	// ownPeek is the longest message, unpacked, that the router's loop decodes to see whom
	// it names. Longer ones are held.
	ownPeek = 64 << 10
	// ownDroppedEvery bounds the WARN line about those that had no room.
	ownDroppedEvery = time.Minute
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

	namesOwn func(arrival) bool // set as self is

	mu      sync.Mutex
	on      map[peer.ID]*arrivedFrom
	own     map[peer.ID]*arrivedFrom // the places for messages that name this member's key
	dropped map[peer.ID]int          // of those, since the last line
	warned  time.Time
	lostOwn *peer.ID      // brought one that the router had noted and nobody looked at
	lost    chan struct{} // lostOwn is set
	entered chan struct{} // a place got a message
}

// arrivedFrom is the list of one sender, oldest first.
type arrivedFrom struct {
	list  list.List // of arrival
	bytes int

	// checks of a place since second began (nextOwn).
	second time.Time
	checks int
}

// arrival is a message that waits, as it came.
type arrival struct {
	from peer.ID
	via  string // its road, as processConsensusMsg takes it; empty: gossip
	data []byte
	held bool // no road of its own checks it now: this check may charge it
	// noted: the router had it, and may drop copies of it.
	noted bool

	// answer takes in the answer to an own request, instead of a message.
	answer func()

	on *listing // its place, nil in a line
	id [32]byte // its name, once it was worked out for a place
}

// name stands for the bytes and the way they are decoded: the bytes of a true
// request are no gossip message.
func (m arrival) name() [32]byte {
	if m.id != ([32]byte{}) {
		return m.id
	}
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
		losses: make(map[peer.ID]int), own: make(map[peer.ID]*arrivedFrom), dropped: make(map[peer.ID]int), lost: make(chan struct{}, 1), entered: make(chan struct{}, 1)}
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
	clear(a.own)
	clear(a.dropped)
	a.lostOwn = nil
}

// resume lists again what comes from now on.
func (a *arrivals) resume() {
	if a != nil {
		a.off.Store(false)
	}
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
		old := l.list.Front().Value.(arrival)
		l.remove(l.list.Front())
		a.keepOwnLocked(old)
	}
	return m.on
}

// gaveWay keeps a message that a line drops, if it names this member's key. This too runs
// on the router's loop, so one that is too long to look at is not kept.
func (a *arrivals) gaveWay(m heldMessage) {
	if n, err := snappy.DecodedLen(m.data); !a.watching() || err != nil || n > ownPeek {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.watching() {
		a.keepOwnLocked(arrival{from: m.from, data: m.data, held: true})
	}
}

// keepOwnLocked gives m, which has no other place any more, one of its peer, if it names
// this member's key and nobody looked at it. Caller must hold a.mu.
func (a *arrivals) keepOwnLocked(m arrival) {
	if a.namesOwn == nil || m.answer != nil {
		return
	}
	judged := func(n [32]byte) bool { return a.looked.has(n) || a.falses.has(n) }
	name := m.name()
	if m.id = name; judged(name) || !a.namesOwn(m) {
		return
	}
	from := m.from
	if a.own[from] == nil && a.sender(from) == "" && len(a.own) >= ownStrangers {
		from = ""
	}
	l := a.own[from]
	if l == nil {
		l = &arrivedFrom{}
		a.own[from] = l
	}
	for e, next := l.list.Front(), (*list.Element)(nil); e != nil; e = next {
		next = e.Next()
		n := e.Value.(arrival).name()
		if n == name {
			return
		}
		if judged(n) {
			l.remove(e)
		}
	}
	if l.list.Len() >= ownListed || l.list.Len() > 0 && l.bytes+len(m.data) > ownBytes {
		a.dropOwnLocked(m, from == "")
		return
	}
	if m.on == nil {
		m.on = &listing{a: a}
	}
	m.on.l, m.on.e = l, nil
	m.on.e = l.list.PushBack(m)
	l.bytes += len(m.data)
	select {
	case a.entered <- struct{}{}:
	default:
	}
}

// mustCheckFirst reports whether the router must not have data before it was checked: it
// names this member's key, or is too long to see that at once.
func (a *arrivals) mustCheckFirst(data []byte) bool {
	if a.namesOwn == nil {
		return false
	}
	if n, err := snappy.DecodedLen(data); err != nil || n > ownPeek {
		return err == nil // what cannot be unpacked names nobody
	}
	return a.namesOwn(arrival{data: data})
}

// nextOwn returns the oldest message of a place whose peer may be served now. It keeps its
// place until it was checked. wait: there are others, for later.
func (a *arrivals) nextOwn(now time.Time) (m arrival, ok, wait bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for from, l := range a.own {
		if l.list.Len() == 0 {
			continue
		}
		if now.Sub(l.second) >= time.Second {
			l.second, l.checks = now, 0
		}
		if l.checks >= ownChecks || a.budget.due(from, now) > 0 {
			wait = true
			continue
		}
		l.checks++
		return l.list.Front().Value.(arrival), true, false
	}
	return m, false, wait
}

// checkOwnPlaces checks the messages in the places that name this member's key, one at a
// time. A false one gives its place back, and its peer pays for the check.
func (s *Service) checkOwnPlaces(ce *ConsensusEngine) {
	defer s.wg.Done()
	for {
		m, ok, wait := s.arrived.nextOwn(time.Now())
		if ok {
			if msg := s.decodeArrived(ce, m); msg != nil {
				s.takeInOne(ce, m, msg)
			}
			m.on.done()
			continue
		}
		var later <-chan time.Time
		if wait {
			later = time.After(ownCheckWait)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.arrived.entered:
		case <-later:
		}
	}
}

// dropOwnLocked counts a message that names this member's key and has no room. In a shared
// place it may be the one copy of an honest peer. Caller must hold a.mu.
func (a *arrivals) dropOwnLocked(m arrival, shared bool) {
	if m.noted || shared {
		a.lostOwn = &m.from
		select {
		case a.lost <- struct{}{}:
		default:
		}
	}
	if from := m.from; a.dropped[from] > 0 || len(a.dropped) < ownStrangers {
		a.dropped[from]++
	} else {
		a.dropped[""]++
	}
	if now := time.Now(); now.Sub(a.warned) >= ownDroppedEvery {
		log.Warn("hotstuff: messages that name this member's key were dropped unchecked, their peer brings more than there is room for",
			"droppedOf", fmt.Sprint(a.dropped))
		a.warned = now
		clear(a.dropped)
	}
}

// takeLostOwn returns the peer that brought a lost message which costs the floor, once.
func (a *arrivals) takeLostOwn() (from peer.ID, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lostOwn == nil {
		return "", false
	}
	from, a.lostOwn = *a.lostOwn, nil
	return from, true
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
	c := arrival{from: m.from, data: m.data, held: true, noted: true}
	if a.looked.has(c.name()) {
		return
	}
	a.add(c)
}

func (a *arrivals) listed() []arrival {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []arrival
	for _, of := range []map[peer.ID]*arrivedFrom{a.own, a.on} {
		for _, l := range of {
			for e := l.list.Front(); e != nil; e = e.Next() {
				out = append(out, e.Value.(arrival))
			}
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
	// Those that name the own key first, then the highest: a good one settles most of the
	// others.
	slices.SortFunc(todo, func(a, b candidate) int {
		if x, y := a.own && a.answer == nil, b.own && b.answer == nil; x != y {
			if x {
				return -1
			}
			return 1
		}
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
		s.lostUnchecked(ce, m.from, s.namesSelf(msg)) // not on profile 1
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

// noteOwnSigned shows the engine a message with this member's own signature, before
// its age or a full slot can drop it (own_heard.go). It costs a check only when the
// message names this member and, at a member that signs, is not in its record. The
// error means that the signature is false; from, if set, pays.
func (s *Service) noteOwnSigned(ce *ConsensusEngine, msg *ConsensusMsg, from peer.ID) error {
	if !s.namesSelf(msg) || !ce.ownNeedsCheck(msg) {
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

// namesSelf reports whether this member is named as the sender of msg.
func (s *Service) namesSelf(msg *ConsensusMsg) bool {
	if s.arrived == nil || s.arrived.self == NonMemberIndex {
		return false
	}
	i, ok := messageSenderIndex(msg)
	return ok && i == s.arrived.self
}

// lossRounds is how many new rounds the lost messages of one sender may cost.
const lossRounds = 3

// lostUnchecked is for a place that has to drop a message within its sender's budget
// without a check while this member abstains. The mark calls it for a message it cannot
// check, which does not happen on profile 1, and guardAbstentionEnd for one that names
// this member's key and had no room (dropOwnLocked). What the message shows is not known:
// a collected floor does not count any more, and the member goes on abstaining until a new
// round of view reports, begun after the loss, gives one, or the operator at a start. One
// sender can cause lossRounds of them, all strangers together as many. A floor from the
// operator is lost only with own, and then always.
func (s *Service) lostUnchecked(ce *ConsensusEngine, from peer.ID, own bool) {
	a := s.arrived
	if !a.watching() || s.ctx.Err() != nil {
		return
	}
	a.lossMu.Lock()
	defer a.lossMu.Unlock()
	sender := a.sender(from)
	if !own && a.losses[sender] >= lossRounds || !ce.dropFloor(own) {
		return
	}
	a.losses[sender]++
	log.Error("ALARM hotstuff: a consensus message was dropped without a check while this member abstains; its vote floor does not count any more, it needs a new one, never lower, from the operator, or from view reports in a start with --consensus.floor-from-reports",
		"from", from, "times", a.losses[sender], "limit", lossRounds)
}

// guardAbstentionEnd makes the end of an abstention wait for the messages that
// have arrived. Start calls it on every profile-1 node before a message can come. It
// goes on after an end: the member can come to wait again.
func (s *Service) guardAbstentionEnd(ce *ConsensusEngine) {
	if ce.p1SetHint.Load() == nil {
		s.arrived.stop()
		return
	}
	if s.arrived == nil {
		s.arrived = newArrivals(s.checkCost)
	}
	s.arrived.self, s.arrived.rule = ce.MyIndex(), ce.EnterRule()
	s.arrived.namesOwn = func(m arrival) bool { return s.namesSelf(s.decodeArrived(ce, m)) }
	lostOwn := func() bool {
		from, lost := s.arrived.takeLostOwn()
		if lost {
			s.lostUnchecked(ce, from, true)
		}
		return lost
	}
	asked := make(chan struct{}, 1)
	ce.setAbstentionGate(func() {
		select {
		case asked <- struct{}{}:
		default:
		}
	})
	if _, pending := ce.VoteFloor(); !pending {
		s.arrived.stop()
	}
	s.wg.Add(2)
	go s.checkOwnPlaces(ce)
	go func() {
		defer s.wg.Done()
		defer s.arrived.stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-s.arrived.lost:
				lostOwn()
				continue
			case <-asked:
			}
			if _, pending := ce.VoteFloor(); !pending {
				continue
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
			ce.answerAbstentionGate(!lostOwn() && ok, shown)
			if _, pending := ce.VoteFloor(); !pending {
				s.arrived.stop()
				if _, again := ce.VoteFloor(); again { // own_heard.go
					s.arrived.resume()
				}
			}
		}
	}()
}

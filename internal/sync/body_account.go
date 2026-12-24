// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"errors"
	gosync "sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/params"
)

// On profile 1 the bodies that came in unasked are counted in bytes, from the
// first byte that is kept until the block was dropped or imported. A body that a
// certificate names doesn't count once it is known to be the right one. What this
// node asks for by hash is counted too, until its import ends, certified or not, under
// the bound of all pots only; what it asks for by range isn't counted here.

// maxBodies bounds what all pots hold together, in full blocks. Half of it is for the
// listed members (membersShare). The places of the current view (bodyAccount.keep) and
// the two of a fetch (fetchTurn) don't depend on it.
const maxBodies = 8

// longestBody is the length of a full block on this profile 1 chain, which no valid
// block exceeds; 0 is the bound of all chains. The gas limit is the chain's, never that
// of a header that came with a body.
func (s *Service) longestBody() uint64 {
	hs := s.cfg.chain.(interface{ Config() *params.ChainConfig }).Config().HotStuff
	if hs == nil || hs.GasLimit == 0 {
		return 0
	}
	return params.Profile1LongestBlock(hs.GasLimit, encoder.MaxBlockChunkSize)
}

// bodyPot is an account with bounds of its own.
type bodyPot uint8

const (
	potOthers  bodyPot = iota // from the topic
	potPushes                 // pushes of peers that aren't listed
	potMembers                // listed consensus members
	potLeader                 // the leader's push of its own block (laneLeader)
	potFetched                // asked for by hash
)

// limits are the bounds of a pot in full blocks (longestBody): what one peer
// may have in it, and all peers together; 0 is no such bound.
//
// Every peer has room for the full block of a view beside the one before it, so
// one peer alone can pass on a chain of full blocks. Together the members have
// room for four such shares and the others for three. What the others push counts
// apart from what they pass on, with one share for all of them: a push is charged
// before it is read, a message from the topic is here by then. The leader's push has
// two full blocks apart from all that, and the member's own share after them. At
// most two views are near enough for it, so it needs no bound together. One block
// from the topic goes beyond the bound of its pot (bodyAccount.over).
//
// These add up to more than maxBodies, which holds for all.
func (p bodyPot) limits() (peer, together uint64) {
	switch p {
	case potLeader:
		return 2, 0
	case potMembers:
		return 2, 8
	case potPushes:
		return 2, 2
	case potFetched:
		return 0, 0
	}
	return 2, 6
}

// ofMembers reports whether the pot is one of the listed members.
func (p bodyPot) ofMembers() bool { return p == potMembers || p == potLeader }

// maxKeptCopies is how many copies of a block from the topic have a place of the
// current view before one of them is known to be right.
const maxKeptCopies = 2

// bodyHandover is how long a body that the validator accepted waits for its
// subscriber. The router drops an accepted message when the queue of the
// subscription is full.
const bodyHandover = 30 * time.Second

type bodyCharge struct {
	pid    peer.ID
	hash   types.Hash
	size   uint64
	pot    bodyPot
	active bool // read, judged or imported; if not, the gate holds the body
	fits   bool // it is the body of the header
	kept   bool // it has a place of the current view, view
	view   uint64
	fetch  *bodyFetch // in potFetched
	until  time.Time  // it has the place that another copy waits for
	member bool       // from a listed member
	late   bool       // its peer was late
	stop   func()     // ends the transfer
	ceded  bool       // it ended for one that goes first, before its time
	timer  *time.Timer
}

// bodyAccount has one entry per body. An entry that isn't active counts as long
// as the gate for blocks without a name has the hash, so it needs no word from
// there.
type bodyAccount struct {
	mu      gosync.Mutex
	size    uint64 // of a full block (longestBody); 0 is the bound of all chains
	total   uint64 // of all pots; 0 is maxBodies full blocks
	charges map[*bodyCharge]struct{}
	handed  map[types.Hash]*bodyCharge
	// over has the blocks from the topic that found no room and are judged beyond the
	// bound, for their seal alone: waiting bodies make room for them then.
	over map[overPlace]*bodyCharge
}

// overPlace is one place in bodyAccount.over: one a pot, and one a peer for a block
// of the current view.
type overPlace struct {
	pot bodyPot
	pid peer.ID // of the current view
}

func (a *bodyAccount) full() uint64 {
	if a.size != 0 {
		return a.size
	}
	return encoder.MaxBlockChunkSize
}

func (a *bodyAccount) most() uint64 {
	if a.total != 0 {
		return a.total
	}
	return maxBodies * a.full()
}

var errBodyTooLong = errors.New("the body is longer than any valid block of the chain")

// tooLong reports whether a block of size bytes is longer than a full one. It gives
// way at its header; that says nothing about its hash or its peer, and another peer
// may send the block with this header at its right length.
func (a *bodyAccount) tooLong(size uint64) bool { return size > a.full() }

// tooLongWire is tooLong for the encoding on the wire, which may be a little longer
// than the block.
func (a *bodyAccount) tooLongWire(size uint64) bool {
	full := a.full()
	return size > 32+full+full/6 // snappy.MaxEncodedLen
}

// membersShare is the part of most that only the pots of the members fill.
func (a *bodyAccount) membersShare() uint64 { return a.most() / 2 }

// bodySums is what counts beside a charge.
type bodySums struct {
	own, pot       uint64 // in its pot: from its peer, and from all
	total, members uint64 // in all pots, and in those of the members
}

// bodyShort says which bound has no room.
type bodyShort uint8

const (
	shortOfNothing bodyShort = iota
	shortOfPeer
	shortOfPot
	shortOfTotal
)

// shortOf returns the first bound that size bytes for c would pass. What isn't for a
// pot of the members leaves them the rest of their share.
func (a *bodyAccount) shortOf(c *bodyCharge, size uint64, n bodySums) bodyShort {
	full := a.full()
	perPeer, together := c.pot.limits()
	total := n.total + size
	if share := a.membersShare(); !c.pot.ofMembers() && n.members < share {
		total += share - n.members
	}
	switch {
	case perPeer != 0 && n.own+size > perPeer*full:
		return shortOfPeer
	case together != 0 && n.pot+size > together*full:
		return shortOfPot
	case total > a.most():
		return shortOfTotal
	}
	return shortOfNothing
}

// bodyFacts is what the account asks about a hash.
type bodyFacts struct {
	held   func(types.Hash) bool  // the gate has the body
	exempt func(*bodyCharge) bool // the right body of a certified block
}

// take sets the charge c to size bytes. It reports false when there is no room;
// a charge that c had before stays.
func (a *bodyAccount) take(c *bodyCharge, size uint64, f bodyFacts) bool {
	size = min(size, a.full()) // the encoding on the wire may be a little longer
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.shortOf(c, size, a.sumLocked(c, f, nil)) != shortOfNothing {
		return false
	}
	a.setLocked(c, size)
	return true
}

func (a *bodyAccount) setLocked(c *bodyCharge, size uint64) {
	if a.charges == nil {
		a.charges = make(map[*bodyCharge]struct{})
	}
	c.size, c.active = size, true
	a.charges[c] = struct{}{}
	a.endOverLocked(c)
}

// keep sets the charge c of a sealed block of view, the current one, to size bytes
// whatever the bounds say. One such place is for the leader's push. Of what comes from
// the topic two blocks of a view have one, as many as are passed on, each with a
// second copy as long as no copy is known to be right.
// The view is the header's: a block proposed again has an older one and no place, but
// it is named by then, gives way to none and is fetched.
func (a *bodyAccount) keep(c *bodyCharge, size, view uint64, f bodyFacts) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	others, copies := make(map[types.Hash]bool), 0
	for o := range a.charges {
		if o == c || !o.kept || o.view != view || !o.active && !f.held(o.hash) || (o.pot == potLeader) != (c.pot == potLeader) {
			continue
		}
		if o.hash == c.hash {
			copies++
		} else {
			others[o.hash] = true
		}
		if c.pot == potLeader || o.hash == c.hash && o.fits || copies >= maxKeptCopies || len(others) >= maxPassedPerView {
			return false
		}
	}
	c.kept, c.view = true, view
	a.setLocked(c, min(size, a.full()))
	return true
}

func (c *bodyCharge) turn() fetchTurn { return fetchTurn{c.member, c.late} }

// takeFetched is take for a body that was asked for by hash. Each side of a fetch
// (fetchTurn) has one place whatever the bounds say. When other transfers of the side
// hold it, a late one ends at once for one that wasn't late, or else the one whose time
// is over first (until), and the caller tries again.
func (a *bodyAccount) takeFetched(c *bodyCharge, size uint64, now time.Time, f bodyFacts) bool {
	if a.take(c, size, f) {
		return true
	}
	stop := func() {}
	defer func() { stop() }() // after the lock
	a.mu.Lock()
	defer a.mu.Unlock()
	var last *bodyCharge
	for o := range a.charges {
		if o.fetch != c.fetch || o == c || o.member != c.member {
			continue
		}
		if last == nil || o.late && !last.late || o.late == last.late && o.until.Before(last.until) {
			last = o
		}
	}
	if last == nil {
		a.setLocked(c, min(size, a.full()))
		return true
	}
	if before := last.late && !c.late; last.stop != nil && (before || now.After(last.until)) {
		last.ceded = before && !now.After(last.until)
		stop, last.stop = last.stop, nil
	}
	return false
}

// hasCeded reports whether the transfer of c ended for another one before its time.
func (a *bodyAccount) hasCeded(c *bodyCharge) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return c.ceded
}

// keptBefore returns the waiting bodies that have a place of another view than view.
func (a *bodyAccount) keptBefore(view uint64) (out []types.Hash) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for o := range a.charges {
		if o.kept && !o.active && o.view != view {
			out = append(out, o.hash)
		}
	}
	return out
}

// sumLocked adds up what counts beside c. It calls each, when not nil, for every such
// charge that counts in the sum of all pots.
func (a *bodyAccount) sumLocked(c *bodyCharge, f bodyFacts, each func(*bodyCharge)) (n bodySums) {
	free, right := make(map[types.Hash]bool), make(map[types.Hash]bool)
	for o := range a.charges {
		if !o.active && !f.held(o.hash) {
			delete(a.charges, o)
			continue
		}
		if o == c {
			continue
		}
		exempt := f.exempt(o)
		if exempt && !right[o.hash] {
			right[o.hash] = true // one copy
		} else {
			n.total += o.size
			if o.pot.ofMembers() {
				n.members += o.size
			}
			if each != nil {
				each(o)
			}
		}
		if o.pot != c.pot {
			continue
		}
		if exempt && !free[o.hash] {
			free[o.hash] = true
			continue
		}
		n.pot += o.size
		if o.pid == c.pid {
			n.own += o.size
		}
	}
	return n
}

// farthest returns the waiting body that gives way first of those that keep size
// bytes for c out, if those in yields (hash to wayRank) are enough to make the room.
// When the bound of all pots keeps c out they give way whatever pot they are in.
func (a *bodyAccount) farthest(c *bodyCharge, size uint64, f bodyFacts, yields map[types.Hash]uint64) (hash types.Hash, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.farthestLocked(c, size, f, yields)
}

func (a *bodyAccount) farthestLocked(c *bodyCharge, size uint64, f bodyFacts, yields map[types.Hash]uint64) (hash types.Hash, ok bool) {
	size = min(size, a.full())
	var waiting []*bodyCharge
	n := a.sumLocked(c, f, func(o *bodyCharge) {
		if _, is := yields[o.hash]; is && !o.active {
			waiting = append(waiting, o)
		}
	})
	left := n
	for _, o := range waiting {
		left.total -= o.size
		if o.pot.ofMembers() {
			left.members -= o.size
		}
		if o.pot == c.pot {
			left.pot -= o.size
			if o.pid == c.pid {
				left.own -= o.size
			}
		}
	}
	if a.shortOf(c, size, left) != shortOfNothing {
		return hash, false
	}
	short := a.shortOf(c, size, n)
	for _, o := range waiting {
		helps := true
		switch short {
		case shortOfPeer:
			helps = o.pot == c.pot && o.pid == c.pid
		case shortOfPot:
			helps = o.pot == c.pot
		case shortOfTotal: // what is in the members' share makes no room for others
			helps = c.pot.ofMembers() || !o.pot.ofMembers() || n.members > a.membersShare()
		}
		if helps && (!ok || yields[o.hash] > yields[hash]) {
			hash, ok = o.hash, true
		}
	}
	return hash, ok
}

// takeOver lets c go on beyond the bound, one block in a pot at a time, if waiting
// bodies can make room for size bytes. A block of the current view goes on without
// them, one of each peer. take or done ends it.
func (a *bodyAccount) takeOver(c *bodyCharge, size uint64, f bodyFacts, yields map[types.Hash]uint64, current bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	place := overPlace{pot: c.pot, pid: c.pid}
	if !current || a.over[place] != nil {
		place.pid = ""
		if a.over[place] != nil {
			return false
		}
		if _, ok := a.farthestLocked(c, size, f, yields); !ok {
			return false
		}
	}
	if a.over == nil {
		a.over = make(map[overPlace]*bodyCharge)
	}
	a.over[place] = c
	return true
}

func (a *bodyAccount) endOverLocked(c *bodyCharge) {
	for _, place := range []overPlace{{pot: c.pot}, {pot: c.pot, pid: c.pid}} {
		if a.over[place] == c {
			delete(a.over, place)
		}
	}
}

// done ends the work on the body of c. The charge stays while the gate holds the
// body, one for all copies.
func (a *bodyAccount) done(c *bodyCharge, f bodyFacts) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.endOverLocked(c)
	if _, ok := a.charges[c]; !ok {
		return
	}
	keep := f.held(c.hash)
	for o := range a.charges {
		if o != c && !o.active && o.hash == c.hash {
			keep = false
		}
	}
	if !keep {
		delete(a.charges, c)
		return
	}
	c.active, c.fits = false, true // the gate keeps no other body
}

// hand keeps the charge of an accepted body until claim. If nobody claims it in
// time it ends, and expired is called.
func (a *bodyAccount) hand(c *bodyCharge, within time.Duration, expired func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.handed == nil {
		a.handed = make(map[types.Hash]*bodyCharge)
	}
	a.handed[c.hash] = c
	c.fits = true
	c.timer = time.AfterFunc(within, func() {
		a.mu.Lock()
		waits := a.handed[c.hash] == c
		if waits {
			delete(a.handed, c.hash)
			delete(a.charges, c)
		}
		a.mu.Unlock()
		if waits {
			expired()
		}
	})
}

// claim takes over the charge of an accepted body, nil when there is none.
func (a *bodyAccount) claim(hash types.Hash) *bodyCharge {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.handed[hash]
	if c != nil {
		delete(a.handed, hash)
		c.timer.Stop()
	}
	return c
}

// comes reports whether the right body of hash is here, or its leader is sending
// it.
func (a *bodyAccount) comes(hash types.Hash) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for c := range a.charges {
		if c.hash == hash && c.active && (c.fits || c.pot == potLeader) {
			return true
		}
	}
	return false
}

func (s *Service) bodyFacts() bodyFacts {
	g := s.unnamed.Load()
	if g == nil {
		return bodyFacts{held: func(types.Hash) bool { return false }, exempt: func(*bodyCharge) bool { return false }}
	}
	return bodyFacts{held: g.here, exempt: func(c *bodyCharge) bool {
		if !c.fits {
			if _, runs := s.pushInflight.Load(c.hash); !runs { // only the right body gets that far
				return false
			}
		}
		return g.names.CertifiedBlock(c.hash)
	}}
}

// bodyPots are the pots for a body of pid, in the order they are tried.
func (s *Service) bodyPots(pid peer.ID, lane blockLane) []bodyPot {
	switch member := s.ListedMember(pid); {
	case member && lane == laneLeader:
		return []bodyPot{potLeader, potMembers}
	case member:
		return []bodyPot{potMembers}
	case lane != laneTopic:
		return []bodyPot{potPushes}
	}
	return []bodyPot{potOthers}
}

// chargeBody counts size bytes of a body that pid sent unasked; nil: there is no
// room for it.
func (s *Service) chargeBody(pid peer.ID, lane blockLane, hash types.Hash, size uint64) *bodyCharge {
	for _, pot := range s.bodyPots(pid, lane) {
		c := &bodyCharge{pid: pid, hash: hash, pot: pot}
		if s.bodies.take(c, size, s.bodyFacts()) {
			return c
		}
	}
	return nil
}

// chargeSealed is chargeBody for a block of view whose seal is right: when there is
// no room, waiting bodies give way to it (growBody).
func (s *Service) chargeSealed(pid peer.ID, lane blockLane, hash types.Hash, size, view uint64) *bodyCharge {
	if c := s.chargeBody(pid, lane, hash, size); c != nil {
		return c
	}
	for _, pot := range s.bodyPots(pid, lane) {
		c := &bodyCharge{pid: pid, hash: hash, pot: pot}
		if s.growBody(c, size, view) {
			return c
		}
	}
	if lane == laneLeader {
		if c := (&bodyCharge{pid: pid, hash: hash, pot: potLeader}); s.keepBody(c, size, view) {
			return c
		}
	}
	return nil
}

// keepBody gives c, a sealed block of view that found no room, a place of the current
// view if that is its view. Bodies that wait since an earlier view and have such
// places give way then. It is for bodies that are here and for the leader's push: no
// other peer's transfer holds one of these places.
func (s *Service) keepBody(c *bodyCharge, size, view uint64) bool {
	g := s.unnamed.Load()
	if g == nil || !g.current(view) {
		return false
	}
	ranks := g.yields(view)
	for _, hash := range s.bodies.keptBefore(view) {
		if _, ok := ranks[hash]; ok {
			g.giveWay(hash)
		}
	}
	return s.bodies.keep(c, size, view, s.bodyFacts())
}

// chargeOver lets a block from the topic that found no room go on until its seal is
// checked, if waiting bodies can make room for it then or it has the current view;
// nil if not.
func (s *Service) chargeOver(pid peer.ID, hash types.Hash, size, view uint64) *bodyCharge {
	g := s.unnamed.Load()
	if g == nil {
		return nil
	}
	c := &bodyCharge{pid: pid, hash: hash, pot: s.bodyPots(pid, laneTopic)[0]}
	if !s.bodies.takeOver(c, size, s.bodyFacts(), g.yields(view), g.current(view)) {
		return nil
	}
	return c
}

// growBody sets c, of a block of view whose seal is right, to size bytes. When there
// is no room the waiting bodies without a name give way, the one farthest from this
// node's view first (wayRank) and none that is as near as c. Their hashes stay with the gate,
// which fetches them when they are named.
func (s *Service) growBody(c *bodyCharge, size, view uint64) bool {
	for {
		if s.bodies.take(c, size, s.bodyFacts()) {
			return true
		}
		g := s.unnamed.Load()
		if g == nil {
			return false
		}
		hash, ok := s.bodies.farthest(c, size, s.bodyFacts(), g.yields(view))
		if !ok {
			return false
		}
		g.giveWay(hash)
	}
}

func (s *Service) bodyDone(c *bodyCharge) { s.bodies.done(c, s.bodyFacts()) }

// claimBody is called by the subscriber for a block from the topic; the function
// it returns, when the block is dealt with.
func (s *Service) claimBody(hash types.Hash) (done func()) {
	c := s.bodies.claim(hash)
	if c == nil {
		return func() {}
	}
	return func() { s.bodyDone(c) }
}

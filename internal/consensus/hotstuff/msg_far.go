// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// farMessages holds back messages for views beyond the engine's future
// window. A true one is no failure: this node may be a thousand views behind,
// and a certificate in it can bring it up. The budget for false
// messages does not cover it. One such message per second is checked for each sender;
// of those that come in between, the one with the highest view waits.
//
// The sender's signature is not checked before a message waits, so nothing
// that is only claimed may push out another's: a slot belongs to the peer
// that delivered the message together with the sender it names, and all peers
// that are not configured share one. The number of slots is therefore fixed
// by the configuration.
//
// The view is only claimed, and one sender's copies of a message can carry
// different certificates. While this member abstains every message that has to wait
// here, or gives way, therefore stays in the list of its peer as well (arrived.go).
type farMessages struct {
	mu    sync.Mutex
	peers map[peer.ID]struct{}
	slots map[farKey]*farSlot
}

// farEvery is the time between two checks for one slot.
const farEvery = time.Second

type farKey struct {
	from   peer.ID // empty for every peer that is not configured
	sender ValidatorIndex
}

type farSlot struct {
	last    time.Time
	waiting *ConsensusMsg
	view    ViewNumber
	from    peer.ID
	via     string // its road, as processConsensusMsg takes it
	rxAt    time.Time
}

// A nil farMessages lets every message through (see newCheckBudget).
func newFarMessages(configured []peer.ID) *farMessages {
	f := &farMessages{peers: make(map[peer.ID]struct{}, len(configured)), slots: make(map[farKey]*farSlot)}
	for _, id := range configured {
		f.peers[id] = struct{}{}
	}
	return f
}

// isFar reports whether msg is for a view the engine would not keep. current
// is the view hint, 0 when it is not known yet.
func isFar(msg *ConsensusMsg, current ViewNumber) bool {
	view := messageView(*msg)
	return current != 0 && view > current && view-current > FutureViewWindow
}

// take reports whether msg may be checked now. Otherwise it waits, or is
// dropped for one with a view at least as high. members is the size of the
// validator set: a sender outside it gets no slot, and its message is refused
// by the check, which costs no pairing.
func (f *farMessages) take(msg *ConsensusMsg, from peer.ID, via string, members int, now, rxAt time.Time) bool {
	if f == nil {
		return true
	}
	sender := passedNoSender
	if i, ok := messageSenderIndex(msg); ok {
		if uint64(i) >= uint64(members) {
			return true
		}
		sender = i
	}
	key := farKey{sender: sender}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.peers[from]; ok {
		key.from = from
	}
	s := f.slots[key]
	if s == nil {
		s = &farSlot{}
		f.slots[key] = s
	}
	if s.waiting == nil && now.Sub(s.last) >= farEvery {
		s.last = now
		return true
	}
	if view := messageView(*msg); s.waiting == nil || view > s.view {
		s.waiting, s.view, s.from, s.via, s.rxAt = msg, view, from, via, rxAt
	}
	return false
}

// due hands out the waiting messages whose turn has come.
func (f *farMessages) due(now time.Time) []lateGossip {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []lateGossip
	for _, s := range f.slots {
		if s.waiting != nil && now.Sub(s.last) >= farEvery {
			out = append(out, lateGossip{msg: s.waiting, from: s.from, via: s.via, rxAt: s.rxAt})
			s.waiting, s.last = nil, now
		}
	}
	return out
}

// SetConfiguredPeers names the peers (members, --p2p.allow-peers, --p2p.peer)
// that have a check budget and far slots of their own; all others share one of
// each. Call before Start.
func (s *Service) SetConfiguredPeers(ids []peer.ID) {
	s.checkCost = newCheckBudget(ids, time.Now())
	s.far = newFarMessages(ids)
	s.arrived.watch(s.checkCost)
}

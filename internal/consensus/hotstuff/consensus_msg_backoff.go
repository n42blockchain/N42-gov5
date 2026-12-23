// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Per-peer back-off for the AM42 consensus_msg sender.

package hotstuff

import (
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

const (
	// consensusMsgFailLimit is the number of consecutive unanswered sends
	// (timeout, reset, read failure) after which a peer is backed off.
	consensusMsgFailLimit = 3
	// consensusMsgBackoffBase is the first back-off period; each further
	// failed probe doubles it up to consensusMsgBackoffMax.
	consensusMsgBackoffBase = 30 * time.Second
	consensusMsgBackoffMax  = 4 * time.Minute
	// An "unsupported" mark lasts consensusMsgBackoffMax, then one probe
	// follows (a peer upgraded in place, or one that answered "na" before
	// its handler was registered, must not stay skipped forever). The mark
	// is also cleared at once when the peerstore reports the protocol.
)

// ConsensusMsgSupportChecker is an optional ConsensusMsgNetwork hook: it
// reports whether the peerstore knows pid to support the protocol (identify
// pushes update it when a peer registers its handler).
type ConsensusMsgSupportChecker interface {
	ConsensusMsgSupported(peer.ID) bool
}

// ErrConsensusMsgUnsupported marks a send that failed because the peer does
// not negotiate /rpc/consensus_msg/1. The transport wraps its negotiation
// error with it; the sender then skips the peer until the mark expires
// (consensusMsgBackoffMax, followed by one probe), the peerstore reports the
// protocol, or the peer leaves the peer list.
var ErrConsensusMsgUnsupported = errors.New("consensus_msg: protocol unsupported by peer")

// consensusMsgPeerSend is one peer's sender state. Its pointer identifies
// the entry: an outcome that arrives after the entry was pruned (the peer
// left the list) is dropped, so a late result never recreates state.
type consensusMsgPeerSend struct {
	unsupported bool
	fails       int           // consecutive unanswered sends
	backoff     time.Duration // current back-off period (0 until the first)
	until       time.Time     // skip until then (back-off or unsupported mark)
	probing     bool          // a probe after the back-off/mark is in flight
}

// consensusMsgTarget is one admitted send. probe marks the single send
// handed out after a back-off or an unsupported mark expired; only its
// outcome may clear probing or double the back-off.
type consensusMsgTarget struct {
	pid   peer.ID
	ent   *consensusMsgPeerSend
	probe bool
}

// consensusMsgSkips counts the sends admit skipped, by reason.
type consensusMsgSkips struct{ unsupported, backoff, probing int }

// consensusMsgSendState holds the sender's per-peer state under its own
// mutex (not the engine's). Entries exist only for peers in the latest
// peer list, so it is bounded by the connection count. The zero value is
// ready; now is a test clock, done a test hook run after each send ends.
type consensusMsgSendState struct {
	mu    sync.Mutex
	now   func() time.Time
	done  func()
	peers map[peer.ID]*consensusMsgPeerSend
}

func (st *consensusMsgSendState) clock() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

// admit prunes state of peers no longer listed (a reconnect starts fresh)
// and returns the sends to make plus the skips by reason. supported may be
// nil; when it reports true for an unsupported-marked peer the mark is
// cleared. A peer in except keeps its state and gets nothing.
func (st *consensusMsgSendState) admit(listed []peer.ID, supported func(peer.ID) bool, except ...peer.ID) (send []consensusMsgTarget, skips consensusMsgSkips) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.peers == nil {
		st.peers = make(map[peer.ID]*consensusMsgPeerSend)
	}
	now := st.clock()
	in := make(map[peer.ID]struct{}, len(listed))
	for _, pid := range listed {
		in[pid] = struct{}{}
	}
	for pid := range st.peers {
		if _, ok := in[pid]; !ok {
			delete(st.peers, pid)
		}
	}
	for _, pid := range listed {
		if slices.Contains(except, pid) {
			continue
		}
		ps := st.peers[pid]
		if ps == nil {
			ps = &consensusMsgPeerSend{}
			st.peers[pid] = ps
		}
		if ps.unsupported && supported != nil && supported(pid) {
			*ps = consensusMsgPeerSend{}
		}
		t := consensusMsgTarget{pid: pid, ent: ps}
		switch {
		case ps.probing:
			skips.probing++
			continue
		case ps.unsupported:
			if now.Before(ps.until) {
				skips.unsupported++
				continue
			}
			ps.probing, t.probe = true, true
		case now.Before(ps.until):
			skips.backoff++
			continue
		case ps.fails >= consensusMsgFailLimit:
			ps.probing, t.probe = true, true
		}
		send = append(send, t)
	}
	return send, skips
}

// record books the outcome of one admitted send. Any answer byte (nil
// err) resets the peer; an unsupported error marks it for
// consensusMsgBackoffMax; any other error counts toward the back-off.
func (st *consensusMsgSendState) record(t consensusMsgTarget, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	ps := t.ent
	if ps == nil || st.peers[t.pid] != ps {
		return // pruned meanwhile
	}
	if err == nil {
		*ps = consensusMsgPeerSend{}
		return
	}
	now := st.clock()
	if t.probe {
		ps.probing = false
	}
	if errors.Is(err, ErrConsensusMsgUnsupported) {
		ps.unsupported = true
		if t.probe || ps.until.Before(now) {
			ps.until = now.Add(consensusMsgBackoffMax)
		}
		return
	}
	if t.probe && ps.unsupported {
		// The probe got no negotiation verdict: count from a fresh start.
		*ps = consensusMsgPeerSend{}
	}
	ps.fails++
	switch {
	case t.probe && ps.fails >= consensusMsgFailLimit:
		ps.backoff = min(max(2*ps.backoff, consensusMsgBackoffBase), consensusMsgBackoffMax)
		ps.until = now.Add(ps.backoff)
	case ps.fails >= consensusMsgFailLimit && ps.backoff == 0:
		ps.backoff = consensusMsgBackoffBase
		ps.until = now.Add(ps.backoff)
	}
}

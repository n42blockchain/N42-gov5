// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Per-peer back-off for the AM42 consensus_msg sender.

package hotstuff

import (
	"errors"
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
)

// ErrConsensusMsgUnsupported marks a send that failed because the peer does
// not negotiate /rpc/consensus_msg/1. The transport wraps its negotiation
// error with it; the sender then skips the peer until it reconnects.
var ErrConsensusMsgUnsupported = errors.New("consensus_msg: protocol unsupported by peer")

// consensusMsgPeerSend is one peer's sender state.
type consensusMsgPeerSend struct {
	unsupported bool
	fails       int           // consecutive unanswered sends
	backoff     time.Duration // current back-off period (0 until the first)
	until       time.Time     // skip the peer until then
	probing     bool          // a probe after the back-off is in flight
}

// consensusMsgSendState holds the sender's per-peer state under its own
// mutex (not the engine's). Entries exist only for peers in the latest
// peer list, so it is bounded by the connection count. The zero value is
// ready; now is a test clock.
type consensusMsgSendState struct {
	mu    sync.Mutex
	now   func() time.Time
	peers map[peer.ID]*consensusMsgPeerSend
}

func (st *consensusMsgSendState) clock() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

// admit prunes state of peers no longer listed (a reconnect starts fresh)
// and returns the peers to send to plus the number skipped.
func (st *consensusMsgSendState) admit(listed []peer.ID) (send []peer.ID, skipped int) {
	st.mu.Lock()
	defer st.mu.Unlock()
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
		ps := st.peers[pid]
		switch {
		case ps == nil:
		case ps.unsupported, ps.probing, now.Before(ps.until):
			skipped++
			continue
		case ps.fails >= consensusMsgFailLimit:
			ps.probing = true // back-off over: one probe
		}
		send = append(send, pid)
	}
	return send, skipped
}

// record books the outcome of one send. Any answer byte (err == nil)
// resets the peer; an unsupported error stops sends until reconnect; any
// other error counts toward the back-off.
func (st *consensusMsgSendState) record(pid peer.ID, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.peers == nil {
		st.peers = make(map[peer.ID]*consensusMsgPeerSend)
	}
	ps := st.peers[pid]
	if err == nil {
		delete(st.peers, pid)
		return
	}
	if ps == nil {
		ps = &consensusMsgPeerSend{}
		st.peers[pid] = ps
	}
	ps.probing = false
	if errors.Is(err, ErrConsensusMsgUnsupported) {
		ps.unsupported = true
		return
	}
	ps.fails++
	if ps.fails >= consensusMsgFailLimit {
		if ps.backoff == 0 {
			ps.backoff = consensusMsgBackoffBase
		} else if ps.backoff *= 2; ps.backoff > consensusMsgBackoffMax {
			ps.backoff = consensusMsgBackoffMax
		}
		ps.until = st.clock().Add(ps.backoff)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"
)

// The repeat of another member's Timeout.
//
// Where not everyone is connected to everyone, a member that missed the first
// copy of a Timeout has no way to it but through others. Gossip does not
// carry the same bytes twice: its cache of seen messages drops a repeat
// without an error, here for 30 to 90 seconds and in other clients until some
// new message arrives, which in a stall may never happen. So an unchanged
// Timeout is passed on again by /rpc/consensus_msg/1, at most once every
// passedAgain, and only when a copy arrives, by whatever road. It ends by
// itself when its signer falls silent or this node's view is past it.

// ownTimeout is this node's last Timeout and whether it went out by request.
type ownTimeout struct {
	mu     sync.Mutex
	msg    *ConsensusMsg
	direct bool
}

// noteOwnTimeout remembers msg, a Timeout this node signed.
func (s *Service) noteOwnTimeout(msg *ConsensusMsg, direct bool) {
	o := &s.ownTimeout
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.msg == nil || messageView(*o.msg) != messageView(*msg) {
		o.direct = false
	}
	o.msg, o.direct = msg, o.direct || direct
}

// ownBefore returns this node's own Timeout for view if it did not go out by
// request yet, and takes it as sent.
func (s *Service) ownBefore(view ViewNumber) *ConsensusMsg {
	o := &s.ownTimeout
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.msg == nil || o.direct || messageView(*o.msg) != view {
		return nil
	}
	o.direct = true
	return o.msg
}

// passOnByRequest sends a checked Timeout of another member to every peer but
// the one it came from. The copy that was checked goes out, not the bytes that
// arrived. This node's own Timeout for the view always goes first.
func (s *Service) passOnByRequest(ce *ConsensusEngine, msg *ConsensusMsg, from peer.ID) {
	if s.consensusMsgNet == nil || msg.Type != MsgTimeout {
		return
	}
	view, current := messageView(*msg), ViewNumber(ce.viewHint.Load())
	if view < current || isFar(msg, current) {
		return
	}
	if signer, ok := messageSenderIndex(msg); !ok || signer == ce.MyIndex() {
		return // its own comes back to it from others
	}
	msgs := make([]*ConsensusMsg, 0, 2)
	if own := s.ownBefore(view); own != nil {
		msgs = append(msgs, own)
	}
	s.sendConsensusMsgs(append(msgs, msg), from)
}

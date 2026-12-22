// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"os"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// gossipVoteLane is N42_GOSSIP_VOTE_LANE=1 (perf-only, off by default): hand
// gossiped votes to their own goroutines instead of processing them on the
// serial gossip loop.
//
// The loop calls ProcessEvent inline, so every message waits for the engine
// lock behind the one before it, and the next sub.Next() waits for both.
// On the leader that queue is where its Round 2 went: a follower's commit
// vote took 6 ms from the follower's publish to the leader's sub.Next()
// (every leader/follower pair alike), against 0 ms for the same vote over a
// Rotor stream (one goroutine per stream) and 0.2 ms for the PrepareQC
// gossiped the other way, to followers whose loops were idle (E1N26 run 7).
// Votes need no order among themselves -- the Rotor path already delivers
// them concurrently and out of order with the gossip copies -- so they get
// a goroutine each; every other message stays on the loop, in order.
var gossipVoteLane = os.Getenv("N42_GOSSIP_VOTE_LANE") == "1"

// gossipVoteLaneMax bounds the vote goroutines in flight; past it a vote is
// processed on the loop as before, which is the backpressure.
const gossipVoteLaneMax = 64

// dispatchGossipMessage is the gossip loop's entry under gossipVoteLane: it
// decodes the message and dispatches it.
func (s *Service) dispatchGossipMessage(data []byte, enc encoder.NetworkEncoding, from peer.ID, rxAt time.Time) {
	var tArrive time.Time
	if contentionDiagEnabled {
		tArrive = time.Now()
	}
	msg, ok := s.decodeConsensusMessage(data, enc, "gossip")
	if !ok {
		return
	}
	s.dispatchConsensusMsg(msg, from, rxAt, tArrive)
}

// dispatchConsensusMsg runs a Vote or CommitVote on its own goroutine while a
// slot is free, anything else inline. The caller is a loop held in s.wg.
func (s *Service) dispatchConsensusMsg(msg *ConsensusMsg, from peer.ID, rxAt, tArrive time.Time) {
	if msg.Type == MsgVote || msg.Type == MsgCommitVote {
		select {
		case s.voteLane <- struct{}{}:
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer func() { <-s.voteLane }()
				_ = s.processConsensusMsg(msg, from, rxAt, tArrive, "gossip")
			}()
			return
		default:
		}
	}
	_ = s.processConsensusMsg(msg, from, rxAt, tArrive, "gossip")
}

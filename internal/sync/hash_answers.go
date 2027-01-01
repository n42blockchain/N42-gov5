// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	gosync "sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// On profile 1 the answers to requests by hash have places, and their bodies are
// counted in bytes, from before the block is read until it is sent.

const (
	// maxHashAnswersPerMember is how many answers to one listed member are made and
	// sent at one time, maxHashAnswersPerPeer how many to one other peer, and
	// maxHashAnswers how many to all peers that aren't listed.
	maxHashAnswersPerMember = 4
	maxHashAnswersPerPeer   = 2
	maxHashAnswers          = 8
	// maxAnswerBodies bounds the bytes of all answers, in full blocks (longestBody).
	// The answers to peers that aren't listed have half of it at most, those to one
	// peer maxPeerAnswerBodies. Half of what they have is for first answers: a peer
	// that isn't listed gets a second one only from the rest. One answer to each
	// listed member is made whatever the others hold.
	maxAnswerBodies     = 8
	maxPeerAnswerBodies = 2
	// hashAnswerWait is how long a request waits for a place and for bytes of its peer.
	hashAnswerWait = 2 * time.Second
	// hashAnswerStall is how long an answer waits for its peer to read on. It is
	// more than longFetchWait: a peer that waits for its own room so long may be cut
	// off and doesn't count it as this node's fault.
	hashAnswerStall = 8 * time.Second
)

// hashAnswer is an answer that is being made or sent.
type hashAnswer struct {
	pid    peer.ID
	member bool
	size   uint64
}

type hashAnswers struct {
	mu   gosync.Mutex
	runs map[*hashAnswer]struct{}
}

// enter returns the place for an answer to pid, or nil when there is none. It counts as
// a full block until set.
func (a *hashAnswers) enter(pid peer.ID, member bool, full uint64) *hashAnswer {
	a.mu.Lock()
	defer a.mu.Unlock()
	var own, others int
	var ownBytes, otherBytes, total uint64
	for r := range a.runs {
		total += r.size
		if !r.member {
			others++
			otherBytes += r.size
		}
		if r.pid == pid {
			own++
			ownBytes += r.size
		}
	}
	room := total+full <= maxAnswerBodies*full && ownBytes+full <= maxPeerAnswerBodies*full
	if member {
		if own >= maxHashAnswersPerMember || own > 0 && !room {
			return nil
		}
	} else {
		most := uint64(maxAnswerBodies / 2)
		if own > 0 {
			most /= 2
		}
		if own >= maxHashAnswersPerPeer || others >= maxHashAnswers || !room || otherBytes+full > most*full {
			return nil
		}
	}
	if a.runs == nil {
		a.runs = make(map[*hashAnswer]struct{})
	}
	r := &hashAnswer{pid: pid, member: member, size: full}
	a.runs[r] = struct{}{}
	return r
}

// set notes the length of the answer.
func (a *hashAnswers) set(r *hashAnswer, size uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r.size = size
}

func (a *hashAnswers) leave(r *hashAnswer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.runs, r)
}

// readOnWriter writes to a stream whose peer has to read on: every piece has
// hashAnswerStall, and the whole until end.
type readOnWriter struct {
	network.Stream
	end time.Time
}

func (w readOnWriter) Write(p []byte) (n int, err error) {
	SetStreamWriteDeadline(w.Stream, min(hashAnswerStall, time.Until(w.end)))
	return w.Stream.Write(p)
}

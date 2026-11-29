// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM43 vote floor: a validator that starts without its consensus journal
// casts no vote until it has learned W0, the highest verified certificate
// view carried in messages from 2f+1 distinct other members, and then no vote
// in any view <= W0+2. An operator floor (--consensus.vote-floor) sets the
// floor directly. The floor is journalled, so a restart keeps it.

package hotstuff

import (
	"math"

	"github.com/n42blockchain/N42/log"
)

// StartVoteFloorCollection puts the engine in the AM43 "no journal" state:
// no Round-1 vote, no CommitVote and no proposal until W0 is learned.
// Timeouts are still sent. Must only be called before the engine starts
// processing events.
func (e *ConsensusEngine) StartVoteFloorCollection() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.voteFloor > 0 {
		return // a floor is already set (operator or journal); nothing to collect
	}
	e.floorPending = true
	e.w0Reports = make(map[ValidatorIndex]ViewNumber)
	log.Warn("hotstuff: journal missing, collecting W0 before voting (AM43)",
		"need", e.w0Need())
}

// RestoreVoteFloor reinstates a journalled floor (AM43 item 4): an
// established floor, or a collection still pending at the crash. Never
// lowers the current floor. Must only be called before the engine starts
// processing events.
func (e *ConsensusEngine) RestoreVoteFloor(floor ViewNumber, pending bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if floor > e.voteFloor {
		e.voteFloor = floor
	}
	if e.voteFloor > 0 {
		e.floorPending = false
		e.w0Reports = nil
		return
	}
	if pending {
		e.floorPending = true
		e.w0Reports = make(map[ValidatorIndex]ViewNumber)
	}
}

// SetOperatorVoteFloor applies the operator floor (AM43 rule 7): this key
// signed nothing above floor (zero: it never signed). It sets the floor
// directly, ends any W0 collection, and never lowers a floor already held
// (from a journal).
// Must only be called before the engine starts processing events.
func (e *ConsensusEngine) SetOperatorVoteFloor(floor ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if floor > e.voteFloor {
		e.voteFloor = floor
	}
	e.floorPending = false
	e.w0Reports = nil
}

// VoteFloor returns the AM43 floor and whether W0 is still being collected.
func (e *ConsensusEngine) VoteFloor() (ViewNumber, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.voteFloor, e.floorPending
}

// w0Need is the number of distinct other members W0 is collected from: 2f+1.
// Caller must hold e.mu.
func (e *ConsensusEngine) w0Need() int {
	return 2*int(e.validatorSet().FaultTolerance()) + 1
}

// observeFloorCert records that member sender carried a verified certificate
// of view certView (AM43 rule 1). Once 2f+1 distinct members other than this
// node have reported, W0 is the highest view among their reports and the
// floor becomes W0+2. The caller has authenticated sender and verified the
// certificate. Caller must hold e.mu.
func (e *ConsensusEngine) observeFloorCert(sender ValidatorIndex, certView ViewNumber) {
	if !e.floorPending || sender == e.myIndex || !e.validatorSet().Contains(sender) {
		return
	}
	if prev, ok := e.w0Reports[sender]; !ok || certView > prev {
		e.w0Reports[sender] = certView
	}
	if len(e.w0Reports) < e.w0Need() {
		return
	}
	var w0 ViewNumber
	for _, v := range e.w0Reports {
		if v > w0 {
			w0 = v
		}
	}
	floor := ViewNumber(math.MaxUint64)
	if w0 <= math.MaxUint64-2 {
		floor = w0 + 2
	}
	k := len(e.w0Reports)
	e.voteFloor, e.floorPending, e.w0Reports = floor, false, nil
	log.Warn("hotstuff: journal missing, vote floor established (AM43)",
		"floor", floor, "w0", w0, "members", k,
		"msg", "journal missing, vote floor "+itoa(uint64(floor))+" (W0 from "+itoa(uint64(k))+" members)")
	// Persist it now; a failure is not fatal: every later vote's journal
	// write carries the floor, and a crash before that re-collects W0 from
	// the pending record already on disk.
	if e.voteJournal != nil && e.isMember() {
		if err := e.voteJournal.JournalVote(e.snapshotState()); err != nil {
			log.Error("hotstuff: could not journal the AM43 vote floor", "floor", floor, "err", err)
		}
	}
}

// observeFloorTimeout feeds a received timeout to the W0 collection: its
// sender signature, its high QC and, if present, its high TC are verified
// first (only while collecting). Caller must hold e.mu.
func (e *ConsensusEngine) observeFloorTimeout(timeout *TimeoutMessage) {
	if !e.floorPending || timeout == nil || timeout.Sender == e.myIndex {
		return
	}
	vs := e.p1Set
	if vs == nil {
		vs = e.validatorSetForView(timeout.View)
	}
	if !e.verifyTimeoutSignature(vs, timeout) {
		return
	}
	if err := e.verifyEmbeddedQC(&timeout.HighQC); err != nil {
		return
	}
	certView := timeout.HighQC.View
	if tc := timeout.HighTC; tc != nil && tc.View > certView {
		if err := e.verifyTCWithSet(tc, e.resolveQCValidatorSet(tc.View, len(tc.Signers))); err == nil {
			certView = tc.View
		}
	}
	e.observeFloorCert(timeout.Sender, certView)
}

func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

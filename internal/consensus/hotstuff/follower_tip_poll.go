// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// A keyless follower advances only on verified Decides. A follower that
// starts behind the chain (a snapshot-bundle join, or a restart) on a quiet
// or stalled chain receives no Decide and therefore never learns that it is
// behind: the sync layer's height tick is gated on the consensus service,
// which a follower does not run. The tip poll closes that gap: while no
// Decide arrives, the follower asks a few peers for their highest commit QC
// (commit_qc/1, Number 0 / Hash 0), verifies each reply exactly as it
// verifies a Decide (H2-v4 commit domain, this chain's identity, the fixed
// profile-1 set, >= quorum signers) and treats the highest verified one as a
// Decide: it range-fetches up to that block and commits it once applied.
// An unverified reply moves nothing.

// TipCommitQC is one peer's unverified answer to a highest-commit-QC
// request: the QC and the number of the block it names (from the header the
// reply carries, whose hash the reader checked equals QC.BlockHash).
type TipCommitQC struct {
	QC     *QuorumCertificate
	Number uint64
	Peer   string
}

// TipCommitQCSource asks connected peers for their highest commit QC. It
// bounds the number of peers asked; the replies are not yet verified.
type TipCommitQCSource func(ctx context.Context) []TipCommitQC

const (
	// followerTipPollFirst is the delay before the first poll after Start
	// (peers are still connecting).
	followerTipPollFirst = 2 * time.Second
	// followerTipPollMin and followerTipPollMax bound the poll interval: it
	// doubles while polls find nothing new and resets when one does.
	followerTipPollMin = 8 * time.Second
	followerTipPollMax = 64 * time.Second
	// followerTipPollTimeout bounds one poll (all peers asked).
	followerTipPollTimeout = 30 * time.Second
)

var (
	errEmptyTipQC       = errors.New("tip commit QC is empty or names no block")
	errTipQCBelowQuorum = errors.New("tip commit QC is below quorum")
)

// SetTipPoll installs the highest-commit-QC source and the numeric catch-up
// it feeds (sync.Service.RequestTipCommitQCs and CatchUpToCommitted). Call
// before Start; without it the follower moves on Decides only.
func (f *DecideFollower) SetTipPoll(src TipCommitQCSource, catchUpTo func(hash types.Hash, number uint64)) {
	f.tipSource = src
	f.tipCatchUpTo = catchUpTo
}

// verifyTipQC verifies a peer's tip QC exactly as handleEnvelope verifies a
// Decide's CommitQC.
func (f *DecideFollower) verifyTipQC(qc *QuorumCertificate) error {
	if qc == nil || qc.View == 0 || qc.BlockHash == (types.Hash{}) {
		return errEmptyTipQC
	}
	g := f.hs.voids.Load()
	g.noteHead(qc, func() bool {
		return qc.SignerCount() >= f.set.QuorumSize() && VerifyH2V4CommitQC(f.identity, qc, f.set) == nil
	})
	if err := g.qc("CommitQC", qc); err != nil {
		return err
	}
	if err := VerifyH2V4CommitQC(f.identity, qc, f.set); err != nil {
		return err
	}
	if qc.SignerCount() < f.set.QuorumSize() {
		return errTipQCBelowQuorum
	}
	return nil
}

// tipPollResult is what one poll found.
type tipPollResult int

const (
	tipPollNothing  tipPollResult = iota // no reply verified
	tipPollUpToDate                      // the verified tip is already committed here
	tipPollNew                           // a verified tip this follower has not committed
)

// pollTip runs one tip poll.
func (f *DecideFollower) pollTip(ctx context.Context) tipPollResult {
	if f.tipSource == nil {
		return tipPollNothing
	}
	var best *TipCommitQC
	for _, r := range f.tipSource(ctx) {
		r := r
		if err := f.verifyTipQC(r.QC); err != nil {
			log.Debug("hotstuff decide follower: tip commit QC refused", "peer", r.Peer, "err", err)
			continue
		}
		if best == nil || r.QC.View > best.QC.View {
			best = &r
		}
	}
	if best == nil {
		return tipPollNothing
	}
	f.mu.Lock()
	done := best.QC.BlockHash == f.tipCommitted
	f.mu.Unlock()
	if done {
		return tipPollUpToDate
	}
	qc := best.QC.Clone()
	f.note(&qc) // before the catch-up brings its block
	log.Info("hotstuff decide follower: verified peer tip commit QC, catching up",
		"peer", best.Peer, "view", qc.View, "number", best.Number, "hash", qc.BlockHash)
	// Bind the number first, so the catch-up commit() asks for is a numeric
	// range target rather than a by-hash fetch.
	if f.tipCatchUpTo != nil && best.Number > 0 {
		f.tipCatchUpTo(qc.BlockHash, best.Number)
	}
	f.commit(qc.View, qc.BlockHash, &qc)
	f.mu.Lock()
	if _, pending := f.pending[qc.BlockHash]; !pending {
		f.tipCommitted = qc.BlockHash
	}
	f.mu.Unlock()
	return tipPollNew
}

// PollTipNow runs one tip poll at once and reports whether it found a
// verified tip this follower had not committed yet. The background loop
// (Start) calls the same poll on its own schedule.
func (f *DecideFollower) PollTipNow(ctx context.Context) bool {
	return f.pollTip(ctx) == tipPollNew
}

// tipPollLoop polls while no Decide arrives within the current interval.
func (f *DecideFollower) tipPollLoop() {
	defer f.wg.Done()
	wait := followerTipPollFirst
	interval := followerTipPollMin
	for {
		t := time.NewTimer(wait)
		select {
		case <-f.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		f.resumeAgain(time.Now())
		f.mu.Lock()
		quiet := time.Since(f.lastDecide) >= interval
		f.mu.Unlock()
		if !quiet {
			// Decides are flowing and drive the follower.
			interval, wait = followerTipPollMin, followerTipPollMin
			continue
		}
		ctx, cancel := context.WithTimeout(f.ctx, followerTipPollTimeout)
		res := f.pollTip(ctx)
		cancel()
		// Back off only while the chain shows nothing new: a poll that found
		// no verifiable reply (no peer yet) retries at the base interval,
		// which bounds it to tipSource's few peers per interval.
		if res == tipPollUpToDate {
			if interval *= 2; interval > followerTipPollMax {
				interval = followerTipPollMax
			}
		} else {
			interval = followerTipPollMin
		}
		wait = interval
	}
}

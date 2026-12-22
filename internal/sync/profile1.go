// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/params"
)

// profile1Chain records that the node runs a Profile-1 chain (mixed
// production standard). Set once at start-up, before the sync service serves.
var profile1Chain atomic.Bool

// ConfigureProfile1 records whether cfg is a Profile-1 chain; the sync
// servers read it for the rules that differ on the profile (standard §3).
func ConfigureProfile1(cfg *params.ChainConfig) {
	profile1Chain.Store(cfg.IsProfile1())
}

// blockByHashMissCode is the result code of a block_by_hash miss: one
// encoding, 0x03 RESOURCE_UNAVAILABLE, on Profile 1 (standard §3, closes
// SYNC B9); the legacy 0x02 + "block not found" elsewhere.
func blockByHashMissCode() byte {
	if profile1Chain.Load() {
		return responseCodeResourceUnavailable
	}
	return responseCodeServerError
}

// committedHeadSource is implemented by chains that record the QC-committed
// head (internal.BlockChain): the HotStuffCommittedHead marker, reported only
// when the canonical row at its height names it.
type committedHeadSource interface {
	HotStuffCommittedHead() (number uint64, hash types.Hash, ok bool, err error)
}

// The node's chain must provide it, or the ceiling silently falls back to
// the current head.
var _ committedHeadSource = (*internal.BlockChain)(nil)

// committedCeilingWarnAt throttles the warning for an untrustworthy marker
// (unix seconds of the last one).
var committedCeilingWarnAt atomic.Int64

// committedServeCeiling returns the highest block number a by-number range
// server may hand out on a Profile-1 chain: the committed head (standard §3,
// "ranges are committed-only"; by-hash serving is not limited by it).
//
// The committed head is the QC-committed marker (HotStuffCommittedHead), not
// CurrentBlock. CurrentBlock is the head pointer the node booted from or last
// moved; it is meant to move only through CommitToCanonical, but a datadir
// can carry a head that was applied and never committed (observed in the
// 2026-12-04 rehearsal: an applied-only block at committed+1 was served to a
// joining follower, which imported it as its head, and every node later
// unwound it when the fleet committed a different block at that height). The
// ceiling is min(current head, committed marker), so neither a stale head
// pointer nor canonical rows above the marker (left by a crash or an
// interrupted rewrite until the next commit truncates them) are served.
//
// Without a marker (no commit recorded yet: a chain still on the history it
// was created with, before the first HotStuff commit) the current head is the
// ceiling, as before. A marker that cannot be trusted (not canonical at its
// height, or unreadable) fails closed: nothing above genesis is served until
// the next commit rewrites it. ok is false off the profile, where serving is
// unchanged.
func (s *Service) committedServeCeiling() (ceiling uint64, ok bool) {
	if !profile1Chain.Load() {
		return 0, false
	}
	current := currentBlockNumberOrZero(s.cfg.chain)
	src, has := s.cfg.chain.(committedHeadSource)
	if !has {
		return current, true
	}
	committed, _, marked, err := src.HotStuffCommittedHead()
	if err != nil {
		now := time.Now().Unix()
		if last := committedCeilingWarnAt.Load(); now-last >= 60 && committedCeilingWarnAt.CompareAndSwap(last, now) {
			log.Warn("range serving: committed head marker is not trustworthy, serving nothing above genesis",
				"current", current, "err", err)
		}
		return 0, true
	}
	if !marked || committed > current {
		return current, true
	}
	return committed, true
}

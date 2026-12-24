// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"math"
	gosync "sync"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/params"
)

// profile1Chain reports whether the chain runs Standard Profile 1. A chain
// whose Config cannot be read (a partial stand-in) counts as not profile 1.
func (s *Service) profile1Chain() (p1 bool) {
	c, ok := s.cfg.chain.(interface{ Config() *params.ChainConfig })
	if !ok {
		return false
	}
	defer func() {
		if recover() != nil {
			p1 = false
		}
	}()
	return c.Config().IsProfile1()
}

// profile1CheckImported runs the deferred proposal check on a block that an
// import path has just applied. On profile 1 the engine casts Round 1 only on
// a checked block (A13, AM19, AM23): an import executes the block but does
// not apply the vote-time clock bound, so a block that reached this node only
// by an import path (fetch by hash, an already-stored re-push or re-gossip, a
// push whose check gave up) still needs the check to be voted. On an applied
// block the check is the static header rules plus the clock bound. No-op on
// other chains.
func (s *Service) profile1CheckImported(blk block.IBlock) {
	if blk == nil || !s.profile1Chain() || !s.blockApplied(blk.Hash(), blk.Number64().Uint64()) {
		return
	}
	if passed, known := s.p1Verdicts.get(blk.Hash()); known {
		// A leader proposes one block again in later views while a height
		// stalls. The engine may have dropped its record of the check since;
		// the check is not repeated, but the engine is told again.
		if n, ok := s.cfg.blockImportNotifier.(PassedBlockNotifier); ok && passed {
			n.NotifyBlockPassedEarlier(blk.Header())
		}
		return
	}
	if s.p1Verdicts.tooEarly(blk.Hash()) {
		return // the check would refuse it again
	}
	// The verdict is kept for the hash, and this may be a peer's copy.
	if !s.bodyFits("stored", blk) {
		return
	}
	s.deferredCheck(blk)
}

// earlyRecheckMargin keeps the timer of a block that came too early from firing
// just before the wall clock reaches the block's time.
const earlyRecheckMargin = 20 * time.Millisecond

// profile1TooEarly takes the refusal of a block whose slot lies ahead of this
// node's clock (B4). It says nothing about the block, so it is no verdict: the
// block is checked again when it is proposed or delivered once its time has
// come, and once by itself at that time if that is within one base view timeout.
func (s *Service) profile1TooEarly(blk block.IBlock) {
	due := time.Unix(int64(min(blk.Time(), math.MaxInt64/2)), 0).Add(-hotstuff.Profile1ClockSkew * time.Second)
	if !s.p1Verdicts.putEarly(blk.Hash(), due) {
		return
	}
	wait := due.Sub(s.p1Verdicts.now())
	base, _ := s.cfg.chain.(interface{ Config() *params.ChainConfig }).Config().HotStuffTimeoutsMs()
	if wait > time.Duration(base)*time.Millisecond {
		return
	}
	// Only the hash is held: a block that is refused a vote is still imported.
	// One that is not here by then is checked after its import.
	hash := blk.Hash()
	time.AfterFunc(max(wait, 0)+earlyRecheckMargin, func() {
		if s.ctx != nil && s.ctx.Err() != nil {
			return
		}
		if b, _ := s.cfg.chain.GetBlockByHash(hash); b != nil {
			s.profile1CheckImported(b)
		}
	})
}

// maxProfile1Verdicts bounds the remembered results of the deferred proposal
// check.
const maxProfile1Verdicts = 256

// profile1Verdicts remembers the final verdict (passed or refused) of the
// deferred proposal check per block hash, so an import path does not run it
// a second time: a refused block stays refused, and a passed block is not
// verified twice. A block that was only too early for this node's clock has no
// verdict; the time from which it can pass is kept instead.
type profile1Verdicts struct {
	mu    gosync.Mutex
	m     map[types.Hash]profile1Verdict
	order []types.Hash
	clock func() time.Time // nil: time.Now
}

type profile1Verdict struct {
	passed bool
	due    time.Time // not zero: no verdict, too early before this time
}

func (v *profile1Verdicts) now() time.Time {
	if v.clock != nil {
		return v.clock()
	}
	return time.Now()
}

func (v *profile1Verdicts) get(h types.Hash) (passed, known bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	r, known := v.m[h]
	return r.passed, known && r.due.IsZero()
}

// tooEarly reports whether the check of the block failed on the clock alone and
// the clock has not reached its time yet.
func (v *profile1Verdicts) tooEarly(h types.Hash) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	r := v.m[h]
	return !r.due.IsZero() && v.now().Before(r.due)
}

func (v *profile1Verdicts) put(h types.Hash, passed bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.putLocked(h, profile1Verdict{passed: passed})
}

// putEarly keeps due for a block without a record and reports whether it did.
func (v *profile1Verdicts) putEarly(h types.Hash, due time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.m[h]; ok {
		return false
	}
	v.putLocked(h, profile1Verdict{due: due})
	return true
}

func (v *profile1Verdicts) putLocked(h types.Hash, r profile1Verdict) {
	if v.m == nil {
		v.m = make(map[types.Hash]profile1Verdict)
	}
	if _, ok := v.m[h]; !ok {
		if len(v.order) >= maxProfile1Verdicts {
			delete(v.m, v.order[0])
			v.order = v.order[1:]
		}
		v.order = append(v.order, h)
	}
	v.m[h] = r
}

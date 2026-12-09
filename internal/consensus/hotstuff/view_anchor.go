// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM46 slot-anchored view timer as amended by AM46a (profile 1,
// I = blockIntervalMs > 0): the first timer of a view entered by QC or TC,
// and the first timer after a start (a fresh genesis or a restart), is
// max(entry + timeout(c), anchor + m(c)): the anchor (the slot the view's
// leader proposes in, capped at entry + I) only guarantees the proposal
// round a margin m(c) = min(timeout(c), ceil(timeout(c) * I / (2 * base_eff))).
// Re-broadcast pacing (rearmBase, the weak-sync catch-up arm, the AM42
// announce) stays now + base_eff.

package hotstuff

import (
	"math"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// profile1ViewTimer is the slot grid and parent-header source of the AM46
// anchor.
type profile1ViewTimer struct {
	genesis    uint64 // G, the genesis timestamp in seconds
	intervalMs uint64 // I, blockIntervalMs
	// headerTime returns the header time (s) of a locally held block; false
	// when the header is not held (the anchor then uses P = 0).
	headerTime func(types.Hash) (uint64, bool)
	// now is the entry clock (tests override it); nil is time.Now.
	now func() time.Time
}

// SetProfile1ViewTimer wires the AM46 anchor: the genesis time G (s), the
// slot interval I (ms) and the header-time lookup of the block certified by
// the highQC. I = 0 leaves every arm at now (AM46 item 1). Call before
// Start (RestoreState arms the restart timer with it).
func (e *ConsensusEngine) SetProfile1ViewTimer(genesis, intervalMs uint64, headerTime func(types.Hash) (uint64, bool)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if intervalMs == 0 {
		e.p1Timer = nil
		return
	}
	e.p1Timer = &profile1ViewTimer{genesis: genesis, intervalMs: intervalMs, headerTime: headerTime}
}

// profile1ViewTimerAnchored reports whether the AM46 anchor is wired.
func (e *ConsensusEngine) profile1ViewTimerAnchored() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.p1Timer != nil
}

// viewAnchor returns the entry reading and the AM46 anchor (unix ms) for
// entering a view now, and false when no anchor applies (the arm then runs
// from now). The highQC is the lock: the QC the profile-1 leader extends
// (proposal.go). entry <= anchor <= entry + I. Caller must hold e.mu.
func (e *ConsensusEngine) viewAnchor() (entry time.Time, anchorMs uint64, ok bool) {
	t := e.p1Timer
	if t == nil || t.intervalMs == 0 {
		return time.Time{}, 0, false
	}
	clock := t.now
	if clock == nil {
		clock = time.Now
	}
	entry = clock()
	entryMs := entry.UnixMilli()
	if entryMs < 0 {
		return time.Time{}, 0, false
	}
	var parent uint64 // P = 0: header not held, arm at once
	if h := e.roundState.LockedQC().BlockHash; h != (types.Hash{}) && t.headerTime != nil {
		if pt, ok := t.headerTime(h); ok {
			parent = pt
		}
	}
	anchorMs = params.Profile1ViewAnchorMs(t.genesis, t.intervalMs, parent, uint64(entryMs))
	offsetMs := anchorMs - uint64(entryMs) // entry <= anchor <= entry + I
	if anchorMs < uint64(entryMs) || offsetMs > t.intervalMs || offsetMs > math.MaxInt64/uint64(time.Millisecond) {
		return time.Time{}, 0, false
	}
	return entry, anchorMs, true
}

// armAnchored arms the AM46a deadline max(entry + timeout(c), anchor +
// m(c)), or now + timeout(c) when no anchor applies. The restart and start
// arms pass c = 0: max(now + base_eff, anchor + m(0)). Caller must hold
// e.mu.
func (e *ConsensusEngine) armAnchored(view ViewNumber, consecutiveTimeouts uint32) {
	entry, anchorMs, ok := e.viewAnchor()
	if !ok {
		e.pacemaker.ResetForView(view, consecutiveTimeouts)
		return
	}
	arm := e.pacemaker.ResetForViewAnchored(view, consecutiveTimeouts, entry, anchorMs, e.p1Timer.intervalMs)
	log.Debug("hotstuff: view timer armed (AM46a slot margin)", "view", view, "c", consecutiveTimeouts,
		"entryMs", entry.UnixMilli(), "anchorMs", anchorMs, "timeoutMs", arm.timeoutMs,
		"marginMs", arm.marginMs, "deadlineMs", arm.deadlineMs, "term", arm.term)
}

// armStartView arms the first view timer of a start (coordinator ruling on
// AM46 M1, with AM46a's formula): max(now + base_eff, anchor + m(0)) from
// the current view, with P = G on a fresh genesis (the genesis QC names no header held,
// P = 0, and P <= G gives sP = 0 either way). The arm stands only for a
// start with no journal and no raised start view. Every start with a
// journal, a restart at view 1 included, re-arms in RestoreState with the
// restored lock's parent time. No-op when no anchor is wired.
func (e *ConsensusEngine) armStartView() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.p1Timer == nil {
		return
	}
	e.syncPacemakerCommittee()
	e.armAnchored(e.roundState.CurrentView(), 0)
}

// resetPacemakerOnEntry is the view-entry arm of advanceToView (AM46 item
// 2 as replaced by AM46a): max(entry + timeout(c), anchor + m(c)) for a
// view this member has not timed out in.
// Entering a view it already sent Timeout(v) in arms now + base_eff,
// unanchored (coordinator ruling on AM46): the timer only paces re-sends
// of that Timeout, as rearmBase does (AM42 item 2).
func (e *ConsensusEngine) resetPacemakerOnEntry(view ViewNumber) {
	if e.roundState.TimedOutInView(view) {
		e.rearmBase(view)
		return
	}
	e.syncPacemakerCommittee()
	e.armAnchored(view, e.roundState.ConsecutiveTimeouts())
}

// wireProfile1ViewTimer hands the engine its AM46 anchor inputs on a
// profile-1 chain with I > 0: G from the stored genesis header and a
// header-time lookup on the node database, then arms the start view's
// timer from the anchor (armStartView). Called by Start before the
// persisted state is restored, so the restart arm is anchored too. A
// genesis that cannot be read leaves the timer unanchored (logged).
func (s *Service) wireProfile1ViewTimer() {
	ce := s.engine.Engine()
	cfg := s.engine.chainConfig
	if ce == nil || cfg == nil || !cfg.IsProfile1() || cfg.HotStuff == nil {
		return
	}
	// The AM45 item 5 start record, with the anchor state actually wired.
	defer func() { log.Info("HotStuff Profile-1 view timer", s.profile1StartRecord()...) }()
	if s.db == nil {
		return
	}
	iv := s.engine.chainConfig.Profile1SlotMs()
	if iv == 0 {
		return
	}
	g, _, err := s.engine.profile1Grid(nil) // the cached G, if already resolved
	if err != nil {
		found := false
		_ = s.db.View(s.ctx, func(tx kv.Tx) error {
			if gh := rawdb.ReadHeaderByNumber(tx, 0); gh != nil {
				g, found = gh.Time, true
			}
			return nil
		})
		if !found {
			log.Warn("hotstuff: AM46 view timer not anchored, genesis header unavailable")
			return
		}
	}
	ce.SetProfile1ViewTimer(g, iv, s.headerTime)
	// The start arm (M1): NewPacemaker armed InitEngine time + base_eff,
	// unanchored. recoverState then re-arms through RestoreState on every
	// start with a journal (or a raised start view), so only a journal-less
	// start at the initial view keeps this arm.
	ce.armStartView()
	log.Info("hotstuff: AM46 slot-anchored view timer", "genesisTime", g, "blockIntervalMs", iv)
}

// profile1StartRecord is the AM45 item 5 start record this service logs:
// the chain's timers and the anchor state actually wired in its engine.
// nil off profile 1.
func (s *Service) profile1StartRecord() []interface{} {
	ce, cfg := s.engine.Engine(), s.engine.chainConfig
	if ce == nil || cfg == nil || !cfg.IsProfile1() || cfg.HotStuff == nil {
		return nil
	}
	return profile1TimerRecord(cfg, ce.profile1ViewTimerAnchored())
}

// headerTime returns the time of a locally stored header.
func (s *Service) headerTime(hash types.Hash) (uint64, bool) {
	var t uint64
	found := false
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		if hdr, err := rawdb.ReadHeaderByHash(tx, hash); err == nil && hdr != nil {
			t, found = hdr.Time, true
		}
		return nil
	})
	return t, found
}

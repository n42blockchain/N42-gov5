// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The leader's signing rule of profile 1 on any chain (perf branch).

package hotstuff

import "os"

// signJournalAll makes the two journal writes profile 1 puts on the leader's
// path -- the entered view (journalViewEntry) and the sealed block's
// reservation (ReserveSealedBlock) -- and the production refusals behind them
// apply on every chain. Perf fleets run without n42Profile, so without this
// their blocks are sealed and pushed before the view is on disk, which
// today's signing rule forbids. On by default on this branch;
// N42_SIGN_JOURNAL_ALL=0 is for the control arm of an A/B only. Profile 1
// always follows the rule and ignores the switch. The AM43 floor itself stays
// a profile-1 rule: without that profile no operator floor exists.
var signJournalAll = os.Getenv("N42_SIGN_JOURNAL_ALL") != "0"

// SetSignJournalAllForTest switches signJournalAll and returns the restore.
func SetSignJournalAllForTest(on bool) func() {
	prev := signJournalAll
	signJournalAll = on
	return func() { signJournalAll = prev }
}

// signJournalRule reports whether this engine journals its view entries and
// seal reservations.
func (e *ConsensusEngine) signJournalRule() bool { return e.profile1() || signJournalAll }

// signJournalRule is the adapter's side of the engine's rule. An adapter
// without a chain config never applied it and still does not.
func (h *HotStuff) signJournalRule() bool {
	return h.chainConfig != nil && (h.chainConfig.IsProfile1() || signJournalAll)
}

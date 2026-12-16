// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Prometheus metrics for HotStuff-2 consensus health monitoring.
// Counters track metricCurrentView (monotonic per view tick),
// metricBlocksCommitted, metricViewChanges, metricTimeouts,
// metricEquivocations and mxOutputDrops; histograms track the
// per-stage latency breakdown of every committed view (propose,
// proposal delivery, execution wait, Round 1 / Round 2 round-trips
// and the end-to-end view duration). Registered via the
// common/metrics wrapper so they appear on the standard /metrics
// endpoint alongside other subsystem counters.

package hotstuff

import (
	"fmt"

	prometheus "github.com/n42blockchain/N42/common/metrics"
)

// HotStuff consensus Prometheus metrics.
var (
	metricCurrentView         = prometheus.GetOrCreateCounter("hotstuff_current_view", true)
	metricBlocksCommitted     = prometheus.GetOrCreateCounter("hotstuff_blocks_committed", false)
	metricViewChanges         = prometheus.GetOrCreateCounter("hotstuff_view_changes", false)
	metricTimeouts            = prometheus.GetOrCreateCounter("hotstuff_timeouts", false)
	metricEquivocations       = prometheus.GetOrCreateCounter("hotstuff_equivocations", false)
	metricCommittedUnexecuted = prometheus.GetOrCreateCounter("hotstuff_committed_unexecuted_total", false)
	// Profile-1 J2 common minimum metric set (n42_* names shared by every client).
	// The hotstuff_* series above stay for existing dashboards.
	metricN42CommittedView   = prometheus.GetOrCreateCounter("n42_committed_view", true)
	metricN42CommittedNumber = prometheus.GetOrCreateCounter("n42_committed_number", true)
	metricN42ViewTimeouts    = prometheus.GetOrCreateCounter("n42_view_timeouts_total", false)
	metricN42TCFormed        = prometheus.GetOrCreateCounter("n42_tc_formed_total", false)
	metricN42Equivocations   = prometheus.GetOrCreateCounter("n42_equivocations_total", false)

	mxOutputDrops             = prometheus.GetOrCreateCounter("hotstuff_output_drops", false)
	// Own Broadcast / SendToValidator outputs lost because the output
	// channel and the reserved network lane were both full (emit).
	mxOwnOutputDrops = prometheus.GetOrCreateCounter("hotstuff_own_output_drops_total", false)
	// Own network outputs that took the reserved lane (output channel full).
	mxOwnOutputReserved = prometheus.GetOrCreateCounter("hotstuff_own_output_reserved_total", false)

	// Consensus member gate (member_gate.go). enabled and members are
	// gauges, so a node running ungated by omission is visible.
	mxGateEnabled          = prometheus.GetOrCreateCounter("hotstuff_consensus_member_gate_enabled", true)
	mxGateMembers          = prometheus.GetOrCreateCounter("hotstuff_consensus_member_count", true)
	mxGateNonMemberIgnored = prometheus.GetOrCreateCounter("hotstuff_consensus_member_gate_nonmember_ignored_total", false)
	mxGateOverBudget       = prometheus.GetOrCreateCounter("hotstuff_consensus_member_gate_over_budget_total", false)
	mxGateDisconnects      = prometheus.GetOrCreateCounter("hotstuff_consensus_member_gate_disconnects_total", false)
	mxRotorForwardRefused  = prometheus.GetOrCreateCounter("hotstuff_rotor_forward_unverified_total", false)

	// Gossip verify-before-forward (gossip_verify.go).
	mxGossipVerifies        = prometheus.GetOrCreateCounter("hotstuff_gossip_verifies_total", false)
	mxGossipDeferred        = prometheus.GetOrCreateCounter("hotstuff_gossip_deferred_total", false)
	mxGossipDeferredDropped = prometheus.GetOrCreateCounter("hotstuff_gossip_deferred_dropped_total", false)
	mxGossipForwardOnce     = prometheus.GetOrCreateCounter("hotstuff_gossip_rewrapped_total", false)
	mxGossipFailureCuts     = prometheus.GetOrCreateCounter("hotstuff_gossip_failure_cuts_total", false)
	mxGateStaleMemberList   = prometheus.GetOrCreateCounter("hotstuff_consensus_member_list_stale_total", false)

	// Set at startup when the recovered consensus state names a committed block
	// that is not on the local canonical chain — the node cannot produce blocks
	// until an operator clears the persisted state (see cmd/hotstuff-reset).
	metricPersistedStateDiverged = prometheus.GetOrCreateCounter("hotstuff_persisted_state_diverged_total", false)

	// Incremented when a leader's consensus parent is not the applied head and
	// production is deferred until it is re-applied. Sustained non-zero on a
	// whole fleet is the restart wedge: consensus locked on a block the startup
	// speculative revert rolled back (see Service.ensureParentApplied).
	metricParentReapplied = prometheus.GetOrCreateCounter("hotstuff_parent_reapplied_total", false)
	// A leader build abandoned because a passive import moved the applied
	// head off its parent mid-build, rebuilt on the same parent in the same
	// view (mxc3 J-rs view 70).
	metricLeaderBuildRetried = prometheus.GetOrCreateCounter("hotstuff_leader_build_retried_total", false)
	// A sealed block dropped because a QC arrived during the build and moved
	// LockedQC past the parent the block was built on. Proposing it anyway
	// would be refused by every voter's extends-check and stall the view, so a
	// non-zero rate here is the chain avoiding a halt, not a fault -- but a
	// SUSTAINED rate means builds are outrunning consensus and the leader is
	// wasting whole views.
	metricProposalStaleParent = prometheus.GetOrCreateCounter("hotstuff_proposal_stale_parent_total", false)

	// S34 (docs/OPEN_ISSUES.md, the stale-re-proposal item; docs/QS_BLOCK_TIME_BUDGET.md
	// 6dk): a leader dropped a sealed block instead of proposing it because it
	// would have been its own JustifyQC block (already committed) -- the
	// self-referential-justify shape found live in round 35zzzk view 6557.
	// Non-zero means the sibling-suppression path in internal/miner is still
	// re-proposing an already-committed block; the guard here is what stops
	// it from costing a view's timeout, not evidence that it stopped
	// happening upstream.
	metricProposalSelfJustify = prometheus.GetOrCreateCounter("hotstuff_proposal_self_justify_total", false)

	// AM38 item 6: a profile-1 sealed block dropped at proposal time because
	// its header view is outside (justify view, proposal view] -- the lock
	// moved to a QC at or above the header view (the parent re-certified)
	// after the miner's re-proposal gate let the block through.
	metricProposalHeaderView = prometheus.GetOrCreateCounter("hotstuff_proposal_header_view_total", false)

	// Committed-head vote rule (committed_head_rule.go), refuse and wait
	// apart (condition 4). Refused: a block-endorsing signature dropped for
	// good because the block conflicts with this node's committed head.
	// Wait: one whose ancestry to the committed head was not resolved yet
	// (counted once per view, block and site). Held/released: commit votes
	// held on a wait and later re-evaluated. Expired: views whose wait
	// budget ended, so the node abstained in them.
	metricCommittedHeadRefused  = prometheus.GetOrCreateCounter("hotstuff_vote_committed_head_refused_total", false)
	metricCommittedHeadWait     = prometheus.GetOrCreateCounter("hotstuff_vote_committed_head_wait_total", false)
	metricCommittedHeadHeld     = prometheus.GetOrCreateCounter("hotstuff_vote_committed_head_held_total", false)
	metricCommittedHeadReleased = prometheus.GetOrCreateCounter("hotstuff_vote_committed_head_released_total", false)
	metricCommittedHeadExpired  = prometheus.GetOrCreateCounter("hotstuff_vote_committed_head_wait_expired_total", false)

	// Vote counts of the last committed view (gauges).
	metricPrepareVotes = prometheus.GetOrCreateCounter("hotstuff_prepare_votes", true)
	metricCommitVotes  = prometheus.GetOrCreateCounter("hotstuff_commit_votes", true)
)

// metricVoteRefused counts votes this node refused to cast, by reason --
// timed_out_view (E7a: it had already sent a Timeout for the view),
// vote_floor / no_journal_abstain (AM43), vote_order (AM48 5a: a vote
// in a higher view was already cast) -- and refused step: prepare
// (Round-1 vote), commit (CommitVote, including the leader's self commit-vote
// with its PrepareQC), resend (the Round-1 re-send on a repeat timeout),
// propose (a leader's proposal, its Round-1 commitment).
func metricVoteRefused(reason, round string) prometheus.Counter {
	return prometheus.GetOrCreateCounter(fmt.Sprintf(
		`hotstuff_votes_refused_total{reason=%q,round=%q}`, reason, round))
}

// metricProposalRefused counts proposals refused before any of their content
// was acted on, by reason -- justify_not_below_view (AM36 item 5, every mode:
// the justify QC is not for an earlier view than the proposal).
func metricProposalRefused(reason string) prometheus.Counter {
	return prometheus.GetOrCreateCounter(fmt.Sprintf(
		`hotstuff_proposals_refused_total{reason=%q}`, reason))
}

// metricProductionRefused counts blocks a profile-1 member refused to build,
// seal or push for a view it may not vote in (AM43 abstention or vote floor,
// E7a own Timeout sent), by reason and stage (trigger, speculative, seal,
// push).
func metricProductionRefused(reason, stage string) prometheus.Counter {
	return prometheus.GetOrCreateCounter(fmt.Sprintf(
		`hotstuff_production_refused_total{reason=%q,stage=%q}`, reason, stage))
}

// Causes of a Timeout this node sends (hotstuff_timeout_sent_total{cause}).
const (
	timeoutCauseTimer    = "timer"    // the view timer expired (OnTimeout), first send or re-broadcast
	timeoutCauseAnnounce = "announce" // a leader behind gives its view up at once (TimeoutViewNow, AM42)
	timeoutCauseCatchup  = "catchup"  // the catch-up exit announced the view (OnCaughtUp, AM42)
	timeoutCauseRestart  = "restart"  // a start with a stored view announced it (AnnounceStartView, AM42)
)

// metricTimeoutSent counts every Timeout message this node broadcasts, by
// cause. hotstuff_timeouts counts timer fires only; this one also counts the
// AM42 sends that do not go through the timer.
// metricViewEntryJournalFailed counts entered views whose durable record
// (AM38 item 9) could not be written.
var metricViewEntryJournalFailed = prometheus.GetOrCreateCounter(`hotstuff_view_entry_journal_failed_total`)

// metricConsensusMsgSent counts AM42 transport requests by the peer's
// answer (0 taken, 1 invalid, 2 rate-limited).
func metricConsensusMsgSent(result byte) prometheus.Counter {
	return prometheus.GetOrCreateCounter(fmt.Sprintf(`hotstuff_consensus_msg_sent_total{result="%d"}`, result))
}

// metricConsensusMsgSkipped counts sends skipped by the per-peer back-off
// (protocol unsupported, or three unanswered sends),
// by reason (unsupported, backoff, probing).
func metricConsensusMsgSkipped(reason string) prometheus.Counter {
	return prometheus.GetOrCreateCounter(fmt.Sprintf(`hotstuff_consensus_msg_skipped_total{reason=%q}`, reason))
}

// metricConsensusMsgSendFailed counts failed sends by reason (unsupported,
// other).
func metricConsensusMsgSendFailed(reason string) prometheus.Counter {
	return prometheus.GetOrCreateCounter(fmt.Sprintf(`hotstuff_consensus_msg_send_failed_total{reason=%q}`, reason))
}

func metricTimeoutSent(cause string) prometheus.Counter {
	return prometheus.GetOrCreateCounter(fmt.Sprintf(`hotstuff_timeout_sent_total{cause=%q}`, cause))
}

// Per-view stage latencies of committed views, in seconds (Prometheus base
// unit, so the default buckets .005s–10s cover the whole consensus range).
// See ViewPhases in view_timing.go for what each stage spans; propose is
// leader-only, delivery/exec_wait are follower-only.
var (
	metricViewProposeSeconds  = prometheus.GetOrCreateHistogram("hotstuff_view_propose_seconds")
	metricViewDeliverySeconds = prometheus.GetOrCreateHistogram("hotstuff_view_proposal_delivery_seconds")
	metricViewExecWaitSeconds = prometheus.GetOrCreateHistogram("hotstuff_view_exec_wait_seconds")
	metricViewRound1Seconds   = prometheus.GetOrCreateHistogram("hotstuff_view_round1_seconds")
	metricViewRound2Seconds   = prometheus.GetOrCreateHistogram("hotstuff_view_round2_seconds")
	metricViewTotalSeconds    = prometheus.GetOrCreateHistogram("hotstuff_view_total_seconds")
)

func updateMetricsBlockCommitted(view ViewNumber) {
	metricCurrentView.Set(view)
	metricBlocksCommitted.Inc()
	metricN42CommittedView.Set(view)
}

// updateMetricsCommittedNumber records the block number of the latest
// committed block (0 = unknown, left unchanged).
func updateMetricsCommittedNumber(number uint64) {
	if number > 0 {
		metricN42CommittedNumber.Set(number)
	}
}

func updateMetricsViewChanged(view ViewNumber) {
	metricCurrentView.Set(view)
	metricViewChanges.Inc()
}

func updateMetricsTimeout() {
	metricTimeouts.Inc()
	metricN42ViewTimeouts.Inc()
}

func updateMetricsEquivocation() {
	metricEquivocations.Inc()
	metricN42Equivocations.Inc()
}

// updateMetricsViewTiming records the per-stage latencies of a committed view.
// Stages that could not be measured on this node (wrong role, missing
// timestamp) are skipped so they do not pollute the distribution with zeros.
func updateMetricsViewTiming(p ViewPhases) {
	observe := func(h interface{ Observe(float64) }, d PhaseDuration) {
		if d.OK {
			h.Observe(d.D.Seconds())
		}
	}
	observe(metricViewProposeSeconds, p.Propose)
	observe(metricViewDeliverySeconds, p.Delivery)
	observe(metricViewExecWaitSeconds, p.ExecWait)
	observe(metricViewRound1Seconds, p.Round1)
	observe(metricViewRound2Seconds, p.Round2)
	observe(metricViewTotalSeconds, p.Total)

	if p.PrepareVoteCount > 0 {
		metricPrepareVotes.Set(uint64(p.PrepareVoteCount))
	}
	if p.CommitVoteCount > 0 {
		metricCommitVotes.Set(uint64(p.CommitVoteCount))
	}
}

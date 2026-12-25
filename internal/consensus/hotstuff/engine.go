// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// HotStuff-2 ConsensusEngine core state and protocol constants.
// Defines FutureViewWindow, the maximum number of views ahead a
// future message may be buffered. Owns the in-memory engine state:
// validator set, current view, pacemaker reference, local BLS key,
// vote collector and message buffers protected by a sync.Mutex.

package hotstuff

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/log"
)

// contentionDiagEnabled gates S14's vote-path contention stamps (see
// contentionStamps in view_timing.go) and the runtime mutex/block profiling
// enabled alongside it in cmd/n42/app.go. Read once at start-up, same pattern
// as internal/miner's N42_BUILD_STALL_DIAG (which keeps working independently
// of this switch). Off by default: no time.Now() calls, no extra fields
// touched, no change to "hotstuff view timing"'s existing output.
// docs/QS_BLOCK_TIME_BUDGET.md 6cb-6ce found ~450ms of an in-tenure cycle's
// 520ms consensus round-trip unattributed to any named wait; this measures it.
var contentionDiagEnabled = os.Getenv("N42_CONTENTION_DIAG") == "1"

// Protocol constants.
const (
	// FutureViewWindow is the maximum number of views ahead a future message can be buffered.
	FutureViewWindow = 50

	// MaxFutureMessages is the maximum number of buffered future-view
	// messages, verified or not (admitFutureMsg enforces it).
	MaxFutureMessages = 256

	// MaxFutureMessagesPerSender bounds the verified future-view messages
	// one sender may hold, every copy counted, so one member cannot crowd
	// out the others.
	MaxFutureMessagesPerSender = 32

	// MaxFutureUnverified bounds the future-view messages buffered without
	// a sender check (their view's validator set is not known exactly
	// yet), within MaxFutureMessages. They never evict a verified message.
	MaxFutureUnverified = 64

	// maxFutureCopiesPerKey bounds the verified future messages kept per
	// (type, view, sender, hash) key (bufferFutureMsg).
	maxFutureCopiesPerKey = 2

	// maxFutureProposalCopies bounds the buffered copies of one signed
	// Proposal (view, sender, block) that differ in unsigned fields; it
	// matches maxJustifyAlts. Each copy takes one of the sender's slots.
	maxFutureProposalCopies = 4

	// MaxImportedBlocks limits the imported block hash cache size.
	MaxImportedBlocks = 64

	// SyncGapThreshold triggers a SyncRequired output when the gap exceeds this.
	SyncGapThreshold = 3

	// MaxRecoveredConsecutiveTimeouts caps recovered consecutive timeouts.
	MaxRecoveredConsecutiveTimeouts = 128
)

// EngineOutput represents actions the consensus engine requests from the outer node.
type EngineOutput struct {
	Type    EngineOutputType
	Message *ConsensusMsg      // for Broadcast/SendToValidator
	Target  ValidatorIndex     // for SendToValidator
	View    ViewNumber         // for ViewChanged/SyncRequired/BlockCommitted
	Hash    types.Hash         // for ExecuteBlock/BlockCommitted
	QC      *QuorumCertificate // for BlockCommitted

	// SyncRequired fields
	LocalView  ViewNumber
	TargetView ViewNumber

	// Equivocation fields
	Validator ValidatorIndex
	Hash1     types.Hash
	Hash2     types.Hash
	// Evidence detail for OutputEquivocationDetected (both signed messages).
	EvidenceKind string // "vote" | "commit_vote" | "proposal"
	PublicKey    []byte
	Msg1, Msg2   []byte // signed bytes
	Sig1, Sig2   []byte

	// Epoch transition fields
	NewEpoch       uint64
	ValidatorCount uint32
	Removed        bool // true if this node was removed from the validator set

	// Direct: an AM42 re-broadcast (or the item-1 announce) of this node's
	// Timeout; it also goes over /rpc/consensus_msg/1.
	Direct bool

	// EmittedAt is S17's diagnostic sender-side stamp (t_emit): set inside
	// emit() itself, so every output carries it with no change at any call
	// site. Zero unless N42_CONTENTION_DIAG=1. See
	// docs/QS_BLOCK_TIME_BUDGET.md 6ck ("the stamps stop before the actual
	// publish") and ConsensusEngine.recordSendStamp.
	EmittedAt time.Time
}

// EngineOutputType identifies the kind of output action.
type EngineOutputType uint8

const (
	OutputBroadcast            EngineOutputType = 1
	OutputSendToValidator      EngineOutputType = 2
	OutputExecuteBlock         EngineOutputType = 3
	OutputBlockCommitted       EngineOutputType = 4
	OutputViewChanged          EngineOutputType = 5
	OutputSyncRequired         EngineOutputType = 6
	OutputEquivocationDetected EngineOutputType = 7
	OutputEpochTransition      EngineOutputType = 8
	OutputEpochStaged          EngineOutputType = 9 // staged validator set needs persistence
	// OutputSpeculativeBuild advises the block producer that this node just
	// voted for block Hash and — by round-robin — leads view View next, so a
	// proposal extending Hash can be built NOW, during the current view's
	// vote rounds. Purely advisory: acting on it, dropping it, or guessing
	// wrong never affects safety (the parked block is proposed only if the
	// real trigger confirms the same parent).
	OutputSpeculativeBuild EngineOutputType = 10
	// OutputRebuild asks the block producer for a freshly sealed block for
	// view View, extending the lock's block Hash: onBlockReady dropped this
	// leader's re-proposal because its header view fell outside (justify
	// view, proposal view] (AM38 item 6). Emitted at most once per view.
	OutputRebuild EngineOutputType = 11
	// OutputOlderCommitQC names the block of a verified CommitQC at or below the
	// last commit: it has to be on the committed chain.
	OutputOlderCommitQC EngineOutputType = 12
	// OutputLockMoved says that the lock moved to the block Hash within view View,
	// which this member leads and has not proposed in: a block on the former lock
	// cannot be proposed any more. One for each such change of the lock.
	OutputLockMoved EngineOutputType = 13
)

// ConsensusEngine is the HotStuff-2 consensus state machine.
//
// An event-driven engine that processes consensus messages and produces output actions.
// The outer node drives it via ProcessEvent() and OnTimeout().
//
// Protocol Flow (optimistic 2-round path):
//  1. Leader broadcasts Proposal{view, block_hash, justify_qc}
//  2. Validators verify and send Vote to leader
//  3. Leader forms PrepareQC, broadcasts PrepareQCMsg
//  4. Validators send CommitVote to leader
//  5. Leader forms CommitQC, broadcasts Decide, advances view
type ConsensusEngine struct {
	mu sync.Mutex

	myIndex   ValidatorIndex
	myAddr    types.Address // own validator address; lets an observer/removed node (myIndex==NonMemberIndex) locate itself in a new set at an epoch boundary
	secretKey common.SecretKey

	// h2V4Identity is set only for an explicitly configured cross-client
	// network. Nil preserves the deployed legacy signing domains exactly.
	h2V4Identity *H2V4ChainIdentity

	epochManager *EpochManager
	reconfigMgr  *ReconfigurationManager
	roundState   *RoundState
	pacemaker    *Pacemaker

	voteCollector    *VoteCollector
	commitCollector  *VoteCollector
	timeoutCollector *TimeoutCollector

	prepareQC         *QuorumCertificate
	previousPrepareQC *QuorumCertificate

	// Output channel for actions requested from the outer node.
	outputCh chan<- EngineOutput

	// ch is the committed-head vote rule's state (committed_head_rule.go).
	ch committedHeadState

	// Block tracking
	importedBlocks  map[types.Hash]bool
	importedParents map[types.Hash]types.Hash // imported blockHash → its parent hash (extends-check at vote time)
	importedFIFO    []types.Hash              // insertion order for bounded eviction; blocks stay known-imported across view changes
	unwinds         uint64                    // unwind notices taken (import_notice.go)
	// appliedHead is the block of the applied marker, as far as this engine was
	// told (the durable notices, the unwind notice, the start); its mark is
	// never evicted (evictOldest). Profile 1 only, zero until the first notice.
	appliedHead appliedMark
	// notDurable (AM35): imported blocks known only through the EARLY
	// execution notice (EventBlockImported with PrePersist set), whose write
	// has not been reported durable yet. A profile-1 commit vote waits until
	// the block leaves this set. Entries are evicted with importedFIFO.
	notDurable map[types.Hash]bool
	// executedBlocks (profile 1, Round-1 execution gate, p1Round1Executed):
	// blocks this node EXECUTED itself, known only from the executed notice
	// (EventBlockImported with Executed set, from the blockchain's executed
	// hook). An applied marker is not execution: a stored-block or
	// snapshot-join import notice never sets it. Bounded by executedFIFO.
	executedBlocks map[types.Hash]bool
	executedFIFO   []types.Hash
	// persistedLock (AM35 lock pitfall, profile 1): the highest lock this
	// node may write to disk. A lock names a block that, after a whole-set
	// crash, every restarted member's timeouts carry as their high QC and
	// the next leader must extend; persisting a lock on a block this node
	// does not hold durably can therefore restart the set locked on a block
	// nobody can serve. snapshotState writes this instead of the in-memory
	// lock; the in-memory lock still governs every vote.
	persistedLock QuorumCertificate
	// Profile 1 only (undecided_commit.go): the highest committed QC whose
	// block is proven to be on this node's own chain, which is what the
	// durable record holds, and the block the service proved last.
	persistedCommitted QuorumCertificate
	ownCommitted       types.Hash
	// checkedBlocks: under deferred execution, blocks the service verified
	// without executing them (the header carries this node's result of the
	// parent; the transactions are includable). Such a block is voted for
	// once its parent is imported. Bounded like importedBlocks.
	checkedBlocks map[types.Hash]bool
	checkedFIFO   []types.Hash
	// headerKnownFIFO (S31): bounded eviction for importedParents entries
	// populated ONLY by EventBlockHeaderKnown (the block has neither been
	// checked nor imported yet) -- see onBlockHeaderKnown.
	headerKnownFIFO  []types.Hash
	pendingProposals map[ViewNumber]types.Hash // view → proposed blockHash awaiting local import before the prepare vote (import-gated voting)
	// pendingJustifyBlocks records, per view, the proposal's JustifyQC.BlockHash
	// so the import-gated vote can enforce the HotStuff extends rule (the
	// proposed block's parent MUST be the justify block). Without it a proposal
	// can carry a high-view JustifyQC while extending a DIFFERENT branch, and
	// voters certify a chain conflicting with the justified one (observed live:
	// a dead same-height sibling re-proposed at a committed height).
	pendingJustifyBlocks map[ViewNumber]types.Hash
	// pendingJustifyViews records, per view, the proposal's JustifyQC.View
	// for the profile-1 header-view range check (AM38 item 6). Allocated on
	// first use.
	pendingJustifyViews map[ViewNumber]ViewNumber
	// pendingJustifyAlts holds, per view, other verified justifies relayed
	// with the same signed proposal (G3, see noteJustifyAlt). Allocated on
	// first use.
	pendingJustifyAlts map[ViewNumber][]justifyAlt
	// g4RefusedView is the last view whose held prepare vote was dropped
	// because the lock moved above its justify (log/metric once per view).
	g4RefusedView       ViewNumber
	equivocationTracker map[ValidatorIndex]types.Hash
	// First verified signature per voter behind the trackers, kept so
	// equivocation evidence carries both signed messages (RPC n42_equivocations).
	equivocationSigs       map[ValidatorIndex][]byte
	commitEquivocationSigs map[ValidatorIndex][]byte
	// Last view whose TC advanced this node (n42_tc_formed_total counts once per view).
	tcCountedView             ViewNumber
	tcCounted                 bool
	voteStats                 voteIntakeStats
	commitEquivocationTracker map[ValidatorIndex]types.Hash
	olderCommits              map[types.Hash]bool // older CommitQCs already looked up (commitByQC)
	timerEndedView            ViewNumber          // the last view this node gave up, signed or not (secondRoundOpen)
	// R1 and commit votes of the last views this node led, for conflicting
	// votes that arrive after the view closed (late_votes.go).
	closedLedViews []*closedLedView
	// Side record of R1 and commit votes seen by a non-leader, for vote
	// equivocation evidence from every member (nonleader_equivocation.go).
	sideVoteViews []*sideVoteView
	// sideVoteVerifies counts the side record's signature verifications.
	sideVoteVerifies uint64
	// sideBucket caps side verifications engine-wide in wall time.
	sideBucket sideVerifyBucket
	// First verified proposal per view for proposal equivocation detection,
	// bounded to the last proposalEquivocationWindow views (FIFO order).
	proposalSeen      map[ViewNumber]*proposalRecord
	proposalSeenOrder []ViewNumber
	// Proposals first seen after their view closed, unverified, for the
	// last lateProposalWindow views (proposal_equivocation.go).
	lateProposals map[ViewNumber]*Proposal

	// twoPhaseVote (chainspec hotstuff.twoPhaseVoteGate) moves the execution
	// guarantee from Round 1 to Round 2 — the order-then-execute shape every
	// production HotStuff descendant uses. Round 1 votes on static validation
	// (leader signature, JustifyQC, DA commitment), decoupling view progress
	// from execution latency; the CommitVote is what waits for the local
	// import, so a CommitQC still proves 2f+1 validators executed the block
	// before it can commit. Off (default) = classic import-gated Round 1.
	twoPhaseVote bool
	// p1Set is the fixed genesis validator set of a profile-1 chain (nil on
	// every other chain): it switches on the profile-1 vote gates and
	// certificate strictness (engine_profile1.go). Set once before Start.
	p1Set *ValidatorSet
	// p1Timer is the AM46 slot-anchored view timer (view_anchor.go): the
	// slot grid and the parent-header lookup. nil arms every timer from
	// now (non-profile-1 chains, I = 0, or no header source wired).
	p1Timer *profile1ViewTimer
	// journalledEntryView is the highest view whose entry was journalled
	// (AM38 item 9, journalViewEntry).
	journalledEntryView ViewNumber
	// entryJournalFailedView is a view whose entry could not be journalled:
	// this member builds, seals, pushes and proposes nothing in it (a
	// restart could restore below it and propose a second block, E15).
	entryJournalFailedView ViewNumber
	// sealReservedView/sealReservedHash are the journalled seal reservation
	// (ConsensusState.SealReserved*): the view and hash of the last block
	// this leader released at the push gate. Profile 1 only.
	sealReservedView ViewNumber
	sealReservedHash types.Hash
	// restoredVoted*/restoredReserved* are the Round-1 commitment and the
	// seal reservation as the journal restored them at start, never moved
	// by later events: a restarted leader's start-view binding
	// (restart_repropose.go). Guarded by e.mu.
	restoredVotedView    ViewNumber
	restoredVotedHash    types.Hash
	restoredReservedView ViewNumber
	restoredReservedHash types.Hash
	// lockMark and commitMark are the AM50 "unverified at restore" marks of
	// the lock and the last committed QC (am50_restore.go). restoreHalt is
	// the latch set when a later authoritative check of a marked lock fails:
	// once set, nothing is signed (signLocked). restoreFailSink makes the
	// failure durable (the service writes the start-refusal marker). All
	// guarded by e.mu.
	lockMark   restoreMark
	commitMark restoreMark
	// failedCommit names a committed QC that FAILED its check (review F3):
	// never installed, persisted as the kind-3 mark of the record holding it.
	failedCommit    restoreMark
	restoreHalt     error
	// diskLow points at the disk guard's signing latch; nil without one.
	diskLow *atomic.Bool
	restoreFailSink func(reason string) error
	// p1SetHint mirrors p1Set for readers that do not hold e.mu (the gossip
	// topic validator, gossip_validator.go).
	p1SetHint atomic.Pointer[ValidatorSet]
	// good holds the checks that succeeded, those made before the engine
	// saw the message included (msg_check.go). It has its own leaf lock.
	good *goodChecks
	// named records the blocks that proposals and certificates named
	// (named_blocks.go). It has its own leaf lock.
	named *namedBlocks
	// p1HeaderViews (AM38 item 6) holds the view that each block header
	// passing the profile-1 vote-time header check carries in its extraData,
	// recorded by VoteGateHeaderCheck off the engine goroutine. Guarded by
	// its own leaf lock, never taken with it held. Bounded by p1HeaderFIFO.
	p1HeaderMu    sync.Mutex
	p1HeaderViews map[types.Hash]ViewNumber
	p1HeaderFIFO  []types.Hash
	// p1HeaderParents holds the parent hash of this node's own sealed
	// blocks (and restart re-proposals), recorded with the header view and
	// bounded by the same FIFO. onBlockReady reads it so the leader's
	// extends check never depends on an import notice for its own block.
	p1HeaderParents map[types.Hash]types.Hash
	// p1HeaderViewRefused is the last view whose proposal was refused for a
	// header-view mismatch, so the refusal is logged and counted once.
	p1HeaderViewRefused ViewNumber
	// ahead serves the warning about proposals ahead of this node's clock
	// (clock_ahead.go). Guarded by e.mu.
	ahead clockAhead
	// p1RebuildView is the last view for which onBlockReady asked the
	// producer for a fresh block (OutputRebuild), so it asks at most once
	// per view. Guarded by e.mu.
	p1RebuildView ViewNumber
	// viewHint mirrors roundState's current view for readers that do not
	// hold e.mu (the gossip topic validator). It only ever lags the real
	// view, never leads it, so a message it calls stale is stale. Zero means
	// unknown.
	viewHint atomic.Uint64
	// lockHint mirrors the view of roundState's lock in the same way; the
	// round state writes it (RoundState.shareLock).
	lockHint atomic.Uint64
	// committedHint mirrors the view of roundState's last committed QC in the same
	// way (RoundState.shareCommitted).
	committedHint atomic.Uint64
	// viewCertObs is the view_cert client (TC gap rule R3), told of every
	// own Timeout and every view entered. Set once before the engine runs;
	// called under e.mu, so it must not block or take e.mu.
	viewCertObs viewCertObserver
	// certCache remembers certificates (QC / TC) that verified, so the
	// copies carried by many timeouts, votes and NewViews cost one pairing
	// check, not one each (AM22(b), cert_cache.go), and remembers failed
	// aggregate checks (v1.4 V14-3). Nil caches nothing.
	certCache *verifiedCertCache
	// Set once by the adapter before the engine is published or started.
	// Kept outside epoch snapshots so restart and validator changes retain
	// the chain's schedule without changing validator-set commitments.
	leaderTenure uint64
	// Rotate-on-timeout activation (see ViewAfterTimeout): when
	// rotateOnTimeout is set, a TC for a view >= rotateOnTimeoutFrom moves
	// to the next tenure window. Set once by the adapter, like leaderTenure.
	rotateOnTimeout     bool
	rotateOnTimeoutFrom ViewNumber
	pendingCommitQC     *PrepareQCMsg // two-phase R2 gate: PrepareQC held until the block imports

	// Batch BLS verification buffers (votes await batch pairing before
	// being added to the collector). Reset on every view change.
	prepareVoteBuf []pendingVote
	commitVoteBuf  []pendingVote

	// Future message buffer
	futureMsgBuffer []futureMsg
	// futureSigSkips counts future Proposal copies whose proposer pairing
	// was skipped (futureProposalSigKnown).
	futureSigSkips uint64
	// Latest verified future timeout reported by each validator. A weak
	// synchronizer may use f+1 distinct reports to recover from legitimately
	// scattered persisted views without trusting a single sender.
	futureTimeouts map[ValidatorIndex]*TimeoutMessage

	// Timing. viewTiming is engine state (guarded by e.mu); lastCommittedTiming
	// is published for out-of-engine observers and guarded by its own leaf lock
	// so a reader never contends with — or deadlocks against — the consensus
	// hot path. timingMu is only ever taken while nothing else is acquired.
	viewTiming          ViewTiming
	timingMu            sync.RWMutex
	lastCommittedTiming *ViewTiming

	// sendByView holds S17's sender-side publish stamps (t_emit -> t_deq ->
	// t_pub0/t_pub1), keyed by the view the message belongs to. Written from
	// handleBroadcast/handleSendToValidator's background goroutines --
	// AFTER the output has already left the engine via emit(), so these
	// goroutines never hold e.mu. sendMu is therefore a second leaf lock,
	// exactly like timingMu: never held while e.mu is held, e.mu never
	// acquired while it is held. publishCommittedTiming claims (pops) a
	// view's entry when that view commits; recordSendStamp bounds the map
	// so a view whose commit vote/broadcast never gets claimed (a timed-out
	// view) cannot leak forever.
	sendMu     sync.Mutex
	sendByView map[ViewNumber]*perViewSendStamps

	// Set when this validator is removed at an epoch boundary.
	removed bool

	// voteJournal durably records a vote commitment before the vote is released
	// to the network. Nil disables journalling (unit tests, embedded harnesses)
	// and restores the pre-journal behaviour.
	voteJournal      VoteJournal
	captureVoteEpoch bool
	unwritten        unwrittenLock // of the own commit vote

	// S19 (docs/QS_BLOCK_TIME_BUDGET.md 6co, write_latch.go): selfProposalHash
	// is the block THIS node most recently proposed as leader, tracked so
	// advanceToView can release a still-waiting write latch
	// (N42_LEADER_WRITE_AFTER_JOURNAL) if the view is abandoned (a timeout)
	// before journalCommitVote ever ran for it. Guarded by e.mu, like every
	// other field above. Zero hash = nothing pending. Only ever set when
	// leaderWriteAfterJournalEnabled.
	selfProposalHash types.Hash

	// writeLatchMu/writeLatches hand a per-block-hash signal from the engine
	// to the leader's own write path (internal/miner), fired once
	// journalCommitVote succeeds in tryFormPrepareQC or once advanceToView
	// abandons the view first. A separate leaf lock from e.mu -- like
	// timingMu/sendMu above -- because the miner's write path waits on the
	// returned latch OUTSIDE e.mu. See write_latch.go.
	writeLatchMu sync.Mutex
	writeLatches map[types.Hash]*writeLatch

	// E7a: journalledTimeoutView is the highest Timeout view known durable;
	// e7aRefusedView/e7aRefusedRounds dedupe the refusal log and metric per
	// (view, round). Guarded by e.mu.
	journalledTimeoutView ViewNumber
	e7aRefusedView        ViewNumber
	e7aRefusedRounds      uint8
	// AM48 5a: voteOrderRefusedView/Rounds dedupe the vote-order refusal
	// log and metric per (view, round), like the E7a pair above.
	voteOrderRefusedView   ViewNumber
	voteOrderRefusedRounds uint8

	// AM43 vote floor: no vote and no proposal in a view <= voteFloor; while
	// floorPending (started without a journal and without the operator
	// floor) no vote or proposal at all. Journalled with the snapshot.
	// Guarded by e.mu.
	voteFloor    ViewNumber
	voids        atomic.Pointer[voidGuard] // void_views.go
	floorPending bool
	// collectedFloor is the highest floor this member collected from view
	// reports while it abstains (abstain.go), 0 before that. leastFloor is the
	// least floor of the record; floorGiven: the operator gave it, or a lower one.
	// reportersSeen is for the log only.
	collectedFloor, leastFloor ViewNumber
	floorGiven                 bool
	floorFromReports           bool // Service.AllowFloorFromReports, for the log
	floorBarred                bool // floorGiven before a message was lost unchecked
	floorZero                  bool // floor 0 from the operator ended an abstention
	floorLocked                bool // voteFloor came into force together with a lock, in this run
	// leastUnwritten: leastFloor is not in the record yet, a write failed.
	leastUnwritten bool
	// ownRaisedLogged is the time of the last line about one more own message (own_heard.go).
	ownRaisedLogged time.Time
	// ownHeard is the note of an own message that was signed elsewhere, nil for none
	// (own_heard.go); restoredView is the view of the record at the start, and
	// oldOwnLogged the time of the last line about an old own message. ownHalt and
	// waitsAgain are the service's (setOwnHalt). heldView: after a halt for a second
	// signer a commit up to this view does not end the wait (waitAfterOwnHalt).
	ownHeard      *ownHeard
	restoredView  ViewNumber
	oldOwnLogged  time.Time
	ownHalt       func(*ownHeard) (onDisk bool)
	waitsAgain    func()
	heldView      ViewNumber
	reportersSeen int
	// abstentionCommits are verified CommitQCs met while abstaining, whose blocks
	// may come after later commits (noteAbstentionCommitLocked).
	abstentionCommits []QuorumCertificate
	// shownFloor is the highest view shown while this member abstains, by its own
	// old messages or by certificates that waited outside the engine; the floor at
	// the end covers it. endGate asks the service for the latter, endAsked: it has
	// not answered yet, arrivedTaken: it has (abstain.go).
	shownFloor             ViewNumber
	endGate                func()
	safetyHalted           func() bool   // the service's halt, nil without a service
	execution              executionGate // committed blocks that the own execution refused (own_execution.go)
	unplacedCommits        []commitName  // verified ones since the last on the own chain (own_execution.go)
	placedCommit           ViewNumber    // the highest view of a commit on the own chain in this run
	endAsked, arrivedTaken bool
	// reportsFrom numbers the losses of an unchecked message while this member
	// abstains (dropFloor). Only a round of view reports begun after the
	// last one gives a floor; roundBegun: there is one. askedFrom is reportsFrom
	// when endGate was asked.
	reportsFrom, askedFrom uint64
	roundBegun             bool
	// operatorFloor is the floor given by the operator (SetOperatorVoteFloor)
	// in this run, the only source a direct floor entry may use
	// (EnterOperatorFloor). Not journalled: the entered view and the raised
	// floor are. Guarded by e.mu.
	operatorFloor ViewNumber
	// floorEntryMode selects the floor-entry prototype (floor_entry.go);
	// FloorEntryOff keeps the TC walk. Guarded by e.mu.
	floorEntryMode FloorEntryMode
	// journalFloor is the highest floor restored from the journal
	// (RestoreVoteFloor): a direct floor entry is one-shot and refuses an
	// operator floor at or below it. Guarded by e.mu.
	journalFloor ViewNumber
	// eventsStarted is set by the first event, timer expiry, announce,
	// view report (built, adopted or floor-setting), view certificate or
	// seal reservation the engine handles; EnterOperatorFloor refuses
	// after it. Guarded by e.mu.
	eventsStarted bool

	// joinCert is the highest join certificate this node formed (V14-1 JC
	// amendment): the f + 1 verified Timeouts of its latest weak-sync join.
	// Journalled with the snapshot (profile 1) and reported by V14-1.
	// Guarded by e.mu.
	joinCert *JoinCertificate

	// entryQC is the highest verified QC this node entered a view by, or was
	// given while it abstained (noteCertWhileAbstaining) (a QC
	// view jump, a view-report QC): journalled unclamped with the view
	// entry (V14-1, EntryQC) and counted for enter() and V14-1 reports. It
	// is never the lock: the lock written to disk stays AM35-clamped.
	// Guarded by e.mu.
	entryQC *QuorumCertificate

	// withheld names the restored certificates not to be sent (ruling 52).
	// Guarded by e.mu.
	withheld withheldCerts
	// lateAnswered is when Timeout(w) was last signed for a view below the own
	// one, by w (answerLateTimeout). Guarded by e.mu.
	lateAnswered map[ViewNumber]time.Time
	ownCerts     ownCerts // own_cert.go
	// ownSigned is the last line of each kind (logOwnSignature). Guarded by e.mu.
	ownSigned map[string]ownSignature

	// reportsWithheldBelow is S of the V14-1 start rule when the journal
	// started with E < S (first upgrade from v1.3, a v1.3 interlude, a
	// damaged entry section): this node signs by its vote record as the pin
	// does but answers no view request, like a v1.3 member, until it holds
	// a certificate with enter() >= S again. 0: not withholding. Guarded by
	// e.mu.
	reportsWithheldBelow ViewNumber
	// reportsWithheldLoggedE is the E of the last "view report refused:
	// E<S" line, so each E is logged once. Guarded by e.mu.
	reportsWithheldLoggedE ViewNumber

	// caughtUpView is the view OnCaughtUp last acted in (AM42), so a second
	// report of the same catch-up exit does nothing. Guarded by e.mu.
	caughtUpView ViewNumber

	// others are the blocks of the other chain once a fork was found, nil before. A new
	// list is stored with the engine mutex held; the writers of the consensus record read
	// it without (offOtherChain).
	others atomic.Pointer[[]types.Hash]
	// kept are the CommitQCs still to be compared, by view (kept_commits.go).
	kept atomic.Pointer[[]QuorumCertificate]
	// forkKept: the evidence of a found fork, with both certificates, is on disk (fork_evidence.go).
	forkKept atomic.Bool
}

// VoteJournal persists the engine's safety state. Implementations MUST make the
// record durable before returning: the engine releases a vote only after a
// successful call, which is what makes the vote recoverable across a crash.
//
// Called with the engine mutex held and on the engine's own goroutine, so an
// implementation must never call back into a locked ConsensusEngine accessor
// (deadlock) — everything it needs is in the supplied snapshot.
type VoteJournal interface {
	JournalVote(state *ConsensusState) error
}

// SetVoteJournal installs the durable vote journal. Call before Start.
func (e *ConsensusEngine) SetVoteJournal(j VoteJournal) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.voteJournal = j
}

// snapshotState builds the persistable consensus state from the round state.
// Caller must hold e.mu.
func (e *ConsensusEngine) snapshotState() *ConsensusState {
	votedView, votedHash, commitVotedView, commitVotedHash := e.roundState.VoteCommitments()
	state := &ConsensusState{
		View:                e.roundState.CurrentView(),
		ConsecutiveTimeouts: e.roundState.ConsecutiveTimeouts(),
		LockedQC:            e.persistableLock(),
		LastCommittedQC:     e.persistableCommitted(),
		LastVotedView:       votedView,
		LastVotedHash:       votedHash,
		LastCommitVotedView: commitVotedView,
		LastCommitVotedHash: commitVotedHash,
		HighestTimeoutView:  e.roundState.HighestTimeoutView(),
		VoteFloor:           e.voteFloor,
		VoteFloorPending:    e.floorPending,
		LeastVoteFloor:      max(e.leastFloor, e.collectedFloor),
		others:              &e.others,
		kept:                &e.kept,
		forkKept:            &e.forkKept,
		seen:                e.others.Load(),
		VoteFloorGiven:      e.floorPending && e.floorGiven,
		VoteFloorBarred:     e.floorPending && e.floorBarred,
		VoteFloorZero:       e.floorZero,
		VoteFloorLocked:     e.floorLocked,
		SealReservedView:    e.sealReservedView,
		SealReservedHash:    e.sealReservedHash,
		ownHeard:            e.ownHeard,
	}
	if e.profile1() {
		// V14-1 durability: the TC and JC this node holds (entered by TC,
		// entered by JC) are written with every record, so the view entry
		// and the Timeout record carry them.
		if tc := e.roundState.HighestTC(); tc != nil {
			c := tc.Clone()
			state.EntryTC = &c
		}
		state.EntryJC = e.joinCert.Clone()
		if e.entryQC != nil {
			qc := e.entryQC.Clone()
			state.EntryQC = &qc
		}
		// An undecided committed QC is kept out of LastCommittedQC, but the
		// view it entered still needs its certificate in the record.
		if qc := e.undecidedSlot(); qc != nil {
			// The slot can have an earlier one. The votes wait for the last, so that one is
			// always in the record: as the entry, or in the slot if the entry is higher.
			c := qc.Clone()
			if last := e.lastForRecord(); e.commitUndecided(last) {
				if qc = last; state.EntryQC != nil && state.EntryQC.View > last.View {
					c = last.Clone()
				}
			}
			state.UndecidedCommit = &c
			if state.EntryQC == nil || qc.View > state.EntryQC.View {
				entry := qc.Clone()
				state.EntryQC = &entry
			}
		}
	}
	if e.captureVoteEpoch {
		state.VoteEpoch = e.snapshotVoteEpoch()
	}
	// Review F3: the record on disk may still hold a failed C (the merge
	// never lowers it); its kind-3 mark rides every write so the merge keeps
	// it with that C.
	// A QC installed at or above the failed one's view came through normal
	// verification (the failed QC itself is never installed), even one for
	// the same block (review N2): the record merge replaces the failed QC
	// with it (review N1), so the mark is retired here.
	if e.failedCommit.isSet() && state.LastCommittedQC.View >= e.failedCommit.view {
		e.failedCommit = restoreMark{}
	}
	if e.failedCommit.isSet() {
		state.FailedCommitView, state.FailedCommitHash = e.failedCommit.view, e.failedCommit.hash
		state.failedCommitSig = bytes.Clone(e.failedCommit.sig)
	}
	return state
}

// persistableLock is the lock snapshotState may write. Outside profile 1 it
// is the in-memory lock. On profile 1 (AM35) it is the in-memory lock only
// when this node holds the locked block durably (imported through a durable
// notice) or it is the genesis QC; otherwise it is the highest lock that
// qualified earlier, and never below the committed QC of the same record (a
// commit QC certifies q durable holders).
//
// Safety does not depend on the lock left out. HotStuff-2's commit safety
// rests on the members that sent a commit vote for the committed block
// keeping a lock at least that high, and journalCommitVote writes the full
// in-memory lock with every commit vote (whose block is durable here by
// the AM35 gate). A lower persisted lock only makes a restarted member
// accept more proposals by the view rule, never conflicting ones a commit
// voter's lock excludes; the merge on disk never lowers a stored lock.
// Caller must hold e.mu.
func (e *ConsensusEngine) persistableLock() QuorumCertificate {
	lock := e.roundState.LockedQC()
	if !e.profile1() {
		return lock.Clone()
	}
	// The committed QC qualifies once its block is known to be on this
	// node's chain, so the persisted lock never falls below the committed QC
	// written with it. An undecided one does not (undecided_commit.go).
	committed := e.persistableCommitted()
	e.raisePersistedLock(&committed)
	if h := lock.BlockHash; lock.View == 0 || (e.importedBlocks[h] && !e.notDurable[h]) {
		e.raisePersistedLock(lock)
	}
	return e.persistedLock.Clone()
}

// raisePersistedLock records qc as written (or writable) to disk if it is
// higher than the current persisted lock. Caller must hold e.mu.
func (e *ConsensusEngine) raisePersistedLock(qc *QuorumCertificate) {
	if qc != nil && qc.View > e.persistedLock.View {
		e.persistedLock = qc.Clone()
	}
}

// SnapshotState returns the persistable consensus state under the engine lock,
// for the service's periodic/commit-time persistence. Taking view, lock and
// vote commitments in one critical section keeps the persisted record internally
// consistent — a field-by-field read could otherwise store a lock from one view
// with a vote from the next.
func (e *ConsensusEngine) SnapshotState() *ConsensusState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotState()
}

// errTimedOutView is returned by the vote journal helpers when a vote is
// refused by E7a (own timeout sent for the view) or the AM43 vote floor.
var errTimedOutView = errors.New("hotstuff: vote refused (E7a timed-out view or AM43 vote floor)")

// voteRefusedAfterTimeout is the gate every vote path checks before it
// journals a vote: E7a -- after sending Timeout(v) this node casts no Round-1
// vote and no CommitVote in view v (and, as the proposal is the leader's
// Round-1 commitment, does not propose in v) -- and the AM43 vote floor: no
// vote or proposal in a view <= the floor, none at all while abstaining
// (journal missing, no operator floor) -- and a committed block that the own execution
// refused (own_execution.go). round names the refused step for the log and the metric.
// Each (view, round) is logged and counted once; repeats log at Debug.
// Caller must hold e.mu.
func (e *ConsensusEngine) voteRefusedAfterTimeout(view ViewNumber, round string) bool {
	var reason string
	switch {
	case e.roundState.TimedOutInView(view):
		reason = "timed_out_view"
	case e.floorPending:
		reason = "no_journal_abstain"
	case view <= e.voteFloor:
		reason = "vote_floor"
	case e.executionWithholdsLocked():
		reason = executionWithholds
	default:
		return false
	}
	bit, ok := e7aRoundBits[round]
	if !ok {
		bit = e7aRoundBits["other"]
	}
	if e.e7aRefusedView != view {
		e.e7aRefusedView, e.e7aRefusedRounds = view, 0
	}
	if e.e7aRefusedRounds&bit != 0 {
		log.Debug("hotstuff: vote refused", "view", view, "round", round, "reason", reason)
		return true
	}
	e.e7aRefusedRounds |= bit
	metricVoteRefused(reason, round).Inc()
	switch reason {
	case "timed_out_view":
		log.Info("hotstuff: vote refused, own timeout already sent for this view (E7a)",
			"view", view, "round", round, "highestTimeoutView", e.roundState.HighestTimeoutView(),
			"reason", reason)
	case "no_journal_abstain":
		log.Warn("journal missing, no floor source, abstaining",
			"view", view, "round", round, "reason", reason)
	case executionWithholds:
		log.Warn("hotstuff: vote refused, this member's execution refused a committed block", "view", view, "round", round, "reason", reason)
	default:
		log.Info("hotstuff: vote refused, view at or below the vote floor (AM43)",
			"view", view, "round", round, "floor", e.voteFloor, "reason", reason)
	}
	return true
}

// errVoteOrder is returned by the vote journal helpers when AM48 5a refuses
// a vote: it would break the increasing view order of this node's votes.
var errVoteOrder = errors.New("hotstuff: vote refused (AM48 5a vote order)")

// voteOrderAbstain turns an AM48 5a refusal from a vote journal helper into
// a plain abstention (no error): the refusal is a decision, logged and
// counted by voteOrderRefused, not a failure of the event. Any other error
// is returned unchanged.
func voteOrderAbstain(err error) error {
	if errors.Is(err, errVoteOrder) {
		return nil
	}
	return err
}

// voteOrderRefused is the AM48 5a gate, checked by the vote journal helpers
// (the single point before a vote is journalled and signed) after
// voteRefusedAfterTimeout, which already gives v > the E7a timeout view.
// With lvv / lcvv the Round-1 / CommitVote watermarks:
//   - prepare: a Round-1 vote (or a proposal, the leader's Round-1
//     commitment) in v needs v > lvv and v > lcvv;
//   - commit: a CommitVote in v needs v >= lvv and v > lcvv.
//
// A re-send of the commitment already recorded for the phase (same view,
// same block: the same deterministic signature) is not a new vote and is
// not refused: the AM42 restarted leader re-emits its journalled proposal
// through the propose path, and a leader may rebuild its PrepareQC. Each (view, round) is logged and counted once.
// Caller must hold e.mu.
func (e *ConsensusEngine) voteOrderRefused(view ViewNumber, hash types.Hash, round string) bool {
	lvv, lvh, lcvv, lcvh := e.roundState.VoteCommitments()
	var refused bool
	switch round {
	case "prepare":
		if view == lvv && hash == lvh {
			return false // re-send of the recorded Round-1 commitment
		}
		refused = view <= lvv || view <= lcvv
	case "commit":
		if view == lcvv && hash == lcvh {
			return false // re-send of the recorded CommitVote
		}
		refused = view < lvv || view <= lcvv
	default:
		return false
	}
	if !refused {
		return false
	}
	bit, ok := e7aRoundBits[round]
	if !ok {
		bit = e7aRoundBits["other"]
	}
	if e.voteOrderRefusedView != view {
		e.voteOrderRefusedView, e.voteOrderRefusedRounds = view, 0
	}
	if e.voteOrderRefusedRounds&bit != 0 {
		log.Debug("hotstuff: vote refused", "view", view, "round", round, "reason", "vote_order")
		return true
	}
	e.voteOrderRefusedRounds |= bit
	metricVoteRefused("vote_order", round).Inc()
	log.Warn("hotstuff: vote refused, a vote in a higher view was already cast (AM48 5a)",
		"view", view, "round", round, "lastVotedView", lvv, "lastVotedHash", lvh,
		"lastCommitVotedView", lcvv, "reason", "vote_order")
	return true
}

var e7aRoundBits = map[string]uint8{"prepare": 1, "commit": 2, "resend": 4, "propose": 8, "other": 16}

// journalViewEntry makes the entered view durable (AM38 item 9, profile 1):
// a SIGKILL after it restores at least this view, so the node does not
// re-enter views it already left and does not lose the back-off count those
// views carry. Votes and Timeouts journal the full state themselves; this
// covers the views a node enters and leaves without sending either (the TC
// and QC jumps, a view whose proposal it never saw). Liveness only: a
// failed write is logged and counted, and the node goes on -- its next vote
// or Timeout journal fails the same way and is refused there -- but it
// produces nothing in that view (productionRefusedLocked:
// view_journal_failed): a restart could restore below the view and propose
// a second block in it. Caller must hold e.mu.
func (e *ConsensusEngine) journalViewEntry(view ViewNumber) {
	if !e.profile1() || e.voteJournal == nil || !e.isMember() || e.journalledEntryView >= view {
		return
	}
	if err := e.writeRecord(e.snapshotState()); err != nil {
		metricViewEntryJournalFailed.Inc()
		e.entryJournalFailedView = view
		log.Error("hotstuff: could not journal the entered view (AM38 item 9)", "view", view, "err", err)
		return
	}
	e.journalledEntryView = view
}

// viewEntryDurable reports whether this node's entry into view is on disk
// as journalViewEntry requires it (AM38 item 9): always true where that
// journal does not apply (not profile 1, no journal, not a member).
// Caller must hold e.mu.
func (e *ConsensusEngine) viewEntryDurable(view ViewNumber) bool {
	if !e.profile1() || e.voteJournal == nil || !e.isMember() {
		return true
	}
	return e.journalledEntryView >= view
}

// journalTimeout records Timeout(view) as sent and makes it durable BEFORE the
// Timeout leaves this node (E7a, AM35 ordering, AM38 item 9). The in-memory
// mark is raised first and kept even if the write fails: refusing votes is the
// safe direction. Returns an error when the record could not be persisted --
// the caller MUST then not send the Timeout. Caller must hold e.mu.
func (e *ConsensusEngine) journalTimeout(view ViewNumber) error {
	if e.silencedByOwnCertLocked() {
		return errAbstaining
	}
	e.roundState.RecordTimeoutView(view)
	if e.voteJournal == nil || !e.isMember() || e.journalledTimeoutView >= view {
		return nil
	}
	if err := e.writeRecord(e.snapshotState()); err != nil {
		log.Error("hotstuff: NOT SENDING TIMEOUT — could not journal it first",
			"view", view, "err", err)
		return err
	}
	e.journalledTimeoutView = view
	return nil
}

// journalPrepareVote durably records a Round 1 vote commitment and, only once it
// is on disk, marks it in the round state. Returns an error when the commitment
// could not be persisted — the caller MUST then abstain: releasing a vote that
// is not on disk is exactly the failure that lets a restart equivocate.
// Caller must hold e.mu.
func (e *ConsensusEngine) journalPrepareVote(view ViewNumber, hash types.Hash) error {
	if e.silencedByOwnCertLocked() {
		return errAbstaining
	}
	// E7a, defense in depth: every caller checks voteRefusedAfterTimeout first.
	if e.voteRefusedAfterTimeout(view, "prepare") {
		return errTimedOutView
	}
	if e.voteOrderRefused(view, hash, "prepare") { // AM48 5a
		return errVoteOrder
	}
	// Non-members never release a vote (sendVote gates on isMember), so there is
	// no commitment to make durable — skip the write, keep the in-memory
	// bookkeeping exactly as it was before the journal existed.
	if e.voteJournal == nil || !e.isMember() {
		e.roundState.RecordVote(view, hash)
		return nil
	}
	st := e.snapshotState()
	if view >= st.LastVotedView { // AM48 5a': never written lower
		st.LastVotedView, st.LastVotedHash = view, hash
	}
	// S18 (docs/QS_BLOCK_TIME_BUDGET.md 6cm): time the journal write itself,
	// diagnostic only -- no change to what is written, when, or under which
	// lock. Aggregated (summed) per view as jpvMs.
	var tJournal time.Time
	if contentionDiagEnabled {
		tJournal = time.Now()
	}
	err := e.writeRecord(st)
	if contentionDiagEnabled {
		e.viewTiming.Contention.journalPrepareVoteMs += time.Since(tJournal)
		e.viewTiming.Contention.journalPrepareVoteOK = true
	}
	if err != nil {
		log.Error("hotstuff: ABSTAINING — could not journal prepare vote before sending",
			"view", view, "blockHash", hash, "err", err)
		return err
	}
	e.roundState.RecordVote(view, hash)
	return nil
}

// journalCommitVote is journalPrepareVote for the Round 2 (Commit) vote.
// Caller must hold e.mu.
func (e *ConsensusEngine) journalCommitVote(view ViewNumber, hash types.Hash) error {
	if e.silencedByOwnCertLocked() {
		return errAbstaining
	}
	if e.voteRefusedAfterTimeout(view, "commit") { // E7a, defense in depth
		return errTimedOutView
	}
	if e.voteOrderRefused(view, hash, "commit") { // AM48 5a
		return errVoteOrder
	}
	if e.voteJournal == nil || !e.isMember() {
		e.roundState.RecordCommitVoteHash(view, hash)
		return nil
	}
	st := e.snapshotState()
	// The lock this commit vote rests on is written in full, never clamped:
	// it is the one commit safety depends on (see persistableLock).
	st.LockedQC = e.roundState.LockedQC().Clone()
	e.raisePersistedLock(&st.LockedQC)
	if view >= st.LastCommitVotedView { // AM48 5a': never written lower
		st.LastCommitVotedView, st.LastCommitVotedHash = view, hash
	}
	// S18: same as journalPrepareVote above; jcvAt is the absolute start
	// time (unix ms) of this call -- on the leader this IS the self-
	// commit-vote journal write inside tryFormPrepareQC (voting.go), the
	// one call in the unstamped PrepareQCFormed->emit() gap (L0, 6cm) that
	// can block on the MDBX writer.
	var tJournal time.Time
	if contentionDiagEnabled {
		tJournal = time.Now()
	}
	err := e.writeRecord(st)
	if contentionDiagEnabled {
		d := time.Since(tJournal)
		e.viewTiming.Contention.journalCommitVoteMs += d
		e.viewTiming.Contention.journalCommitVoteAtMs = tJournal.UnixMilli()
		e.viewTiming.Contention.journalCommitVoteOK = true
	}
	if err != nil {
		log.Error("hotstuff: ABSTAINING — could not journal commit vote before sending",
			"view", view, "blockHash", hash, "err", err)
		e.noteUnwrittenLock(&st.LockedQC, err)
		return err
	}
	e.roundState.RecordCommitVoteHash(view, hash)
	return nil
}

// ownSignature is what an own message was signed for; no block is the zero hash.
type ownSignature struct {
	view  ViewNumber
	block types.Hash
}

// logOwnSignature writes one line for an own signature on profile 1. It is called when
// the record that covers the signature is on disk and before the message leaves; the same
// one sent again gives no new line. The text has the same form in every client. Caller
// must hold e.mu.
func (e *ConsensusEngine) logOwnSignature(kind string, view ViewNumber, block types.Hash) {
	sig := ownSignature{view, block}
	if last, ok := e.ownSigned[kind]; ok && last == sig || !e.profile1() || e.voteJournal == nil || !e.isMember() {
		return
	}
	if e.ownSigned == nil {
		e.ownSigned = make(map[string]ownSignature)
	}
	e.ownSigned[kind] = sig
	name := "none"
	if block != (types.Hash{}) {
		name = block.Hex()
	}
	log.Info(fmt.Sprintf("own signature kind=%s view=%d block=%s", kind, view, name), "view", view)
}

type futureMsg struct {
	view   ViewNumber
	sender ValidatorIndex
	// verified: the sender's signature (a PrepareQC message: its QC and
	// envelope binding) checked against the exact set of view.
	verified bool
	msg      ConsensusMsg
	// raw is msg's wire encoding (nil if it did not encode), for the
	// byte-identical dedup in bufferFutureMsg.
	raw []byte
	// from is the peer that delivered msg, passed on at replay.
	from string
}

// futureMsgSetLocked is the validator set of view when this node knows it
// exactly: the genesis set on profile 1, the current set within the
// current epoch (or without epochs), the staged set in the next epoch.
// Nil otherwise. Caller must hold e.mu.
//
// Known gap (review of 1299863b, finding 2): with epochs on and no next
// set staged (the usual no-reconfiguration case) a next-epoch view gets
// nil, so honest messages for the first views after the boundary go to
// the unverified bucket, where forged ones at the same view can push them
// out. It only hurts a node behind at the boundary, which recovers on a
// timeout or a QC; carrying the current set forward when nothing is
// staged would close it.
func (e *ConsensusEngine) futureMsgSetLocked(view ViewNumber) *ValidatorSet {
	if e.p1Set != nil {
		return e.p1Set
	}
	em := e.epochManager
	if !em.EpochsEnabled() {
		return e.validatorSet()
	}
	switch em.EpochForView(uint64(view)) {
	case em.CurrentEpoch():
		return e.validatorSet()
	case em.CurrentEpoch() + 1:
		if em.HasStagedNext() {
			return em.PeekNextSet()
		}
	}
	return nil
}

// checkFutureMsg checks a future message's sender against vs before it is
// buffered: a Proposal's proposer is view's leader and signed it and its
// JustifyQC (and PrepareQC, if any) verifies, a Vote's,
// CommitVote's or Timeout's signer signed it, a PrepareQC message's QC is bound to its
// envelope and verifies (its sender is view's leader). checked is false
// for a type with no sender check here. Caller must hold e.mu.
func (e *ConsensusEngine) checkFutureMsg(msg ConsensusMsg, view ViewNumber, vs *ValidatorSet) (sender ValidatorIndex, checked, ok bool) {
	sig := func(signer ValidatorIndex, signature, signed []byte) bool {
		pk, err := vs.GetPublicKey(signer)
		return err == nil && VerifyBLSSignature(signature, pk, signed)
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		// The certificates are not covered by the proposer's signature: a
		// copy with a bad JustifyQC or PrepareQC is dropped here, so it
		// cannot take a slot of the genuine one (second review, finding 1).
		return p.Proposer, true, p.Proposer == e.LeaderForView(view, vs) &&
			(e.futureProposalSigKnown(view, p) ||
				sig(p.Proposer, p.Signature, e.proposalSigningMessage(view, p.BlockHash))) &&
			(p.JustifyQC.View == 0 || e.verifyQCAnyDomainWithSet(&p.JustifyQC,
				e.resolveQCValidatorSet(p.JustifyQC.View, len(p.JustifyQC.Signers))) == nil) &&
			(p.PrepareQC == nil || e.verifyQCWithSet(p.PrepareQC,
				e.resolveQCValidatorSet(p.PrepareQC.View, len(p.PrepareQC.Signers))) == nil)
	case *Vote:
		return p.Voter, true, sig(p.Voter, p.Signature, e.voteSigningMessage(view, p.BlockHash))
	case *CommitVote:
		return p.Voter, true, sig(p.Voter, p.Signature, e.commitSigningMessage(view, p.BlockHash))
	case *TimeoutMessage:
		return p.Sender, true, sig(p.Sender, p.Signature, e.timeoutSigningMessage(view))
	case *PrepareQCMsg:
		return e.LeaderForView(view, vs), true, p.QC.View == p.View && p.QC.BlockHash == p.BlockHash &&
			e.verifyQCWithSet(&p.QC, vs) == nil
	}
	return 0, false, false
}

// futureProposalSigKnown reports whether a verified buffered copy of the
// same (view, proposer, block) carries the same signature bytes, so a copy
// that differs only in unsigned fields skips the proposer pairing (the
// same bytes over the same signed message give the same verdict). Counted
// in futureSigSkips. Caller must hold e.mu.
func (e *ConsensusEngine) futureProposalSigKnown(view ViewNumber, p *Proposal) bool {
	for _, fm := range e.futureMsgBuffer {
		q, ok := fm.msg.Payload.(*Proposal)
		if ok && fm.verified && fm.view == view && q.Proposer == p.Proposer && q.BlockHash == p.BlockHash &&
			bytes.Equal(q.Signature, p.Signature) {
			e.futureSigSkips++
			return true
		}
	}
	return false
}

// bufferFutureMsg keeps msg for view. A byte-identical copy of a buffered
// message is dropped first, before any check. A message whose view's set
// is known exactly is verified (checkFutureMsg) and dropped when it fails,
// so a forged message claiming a member's index costs that member nothing.
// A verified Proposal whose justify is below the lock is dropped (it can
// never be voted). Other verified messages keep at most
// maxFutureCopiesPerKey copies per (type, view, sender, block hash).
// Everything else, the bounds and the choice among copies of one signed
// Proposal, is admitFutureMsg's. Caller must hold e.mu.
func (e *ConsensusEngine) bufferFutureMsg(view ViewNumber, msg ConsensusMsg, from string) {
	// The same bytes get the same verdict, so a replay costs no crypto and
	// cannot poison the check.
	raw, encErr := EncodeConsensusMsg(&msg)
	if encErr != nil {
		raw = nil
	}
	if raw != nil {
		for _, fm := range e.futureMsgBuffer {
			if fm.view == view && fm.msg.Type == msg.Type && bytes.Equal(fm.raw, raw) {
				log.Debug("hotstuff: future message dropped, byte-identical duplicate", "type", msg.Type, "view", view)
				return
			}
		}
	}
	vs := e.futureMsgSetLocked(view)
	var (
		sender          ValidatorIndex
		checked, passed bool
	)
	if vs != nil {
		sender, checked, passed = e.checkFutureMsg(msg, view, vs)
		if checked && !passed {
			log.Debug("hotstuff: future message dropped, sender check failed", "type", msg.Type, "view", view)
			return
		}
	}
	verified := checked && passed
	e.noteBufferedCertsWhileAbstaining(&msg)
	entry := futureMsg{view: view, sender: sender, verified: verified, msg: msg, raw: raw, from: from}
	if verified {
		if prop, ok := msg.Payload.(*Proposal); ok {
			if prop.JustifyQC.View < e.roundState.LockedQC().View {
				log.Debug("hotstuff: future proposal dropped, justify below the lock",
					"view", view, "justifyView", prop.JustifyQC.View, "lockView", e.roundState.LockedQC().View)
				return
			}
		} else {
			// Unsigned extras (HighTC, HighQC) may differ between copies;
			// a third copy with the same signed content is dropped.
			hash, copies := futureMsgHash(msg), 0
			for _, fm := range e.futureMsgBuffer {
				if fm.verified && fm.sender == sender && fm.view == view && fm.msg.Type == msg.Type && futureMsgHash(fm.msg) == hash {
					copies++
				}
			}
			if copies >= maxFutureCopiesPerKey {
				log.Debug("hotstuff: future message dropped, duplicate", "type", msg.Type, "sender", sender, "view", view)
				return
			}
		}
	}
	if !e.admitFutureMsg(entry) {
		return
	}
	// Only now: a proposal that is not kept is not acted on either.
	if prop, ok := msg.Payload.(*Proposal); ok && verified {
		e.nameByProposal(prop)
	}
}

// admitFutureMsg is the only place an entry enters the future buffer. It
// enforces, every copy counted:
//   - copies of one signed Proposal (view, sender, block): at most
//     maxFutureProposalCopies, chosen by proposalCopyVictim; the last kept
//     copy of a TxRootHash is never evicted for another copy;
//   - a verified sender: at most MaxFutureMessagesPerSender; at the cap the
//     victim is the sender's highest-view entry (a non-Proposal one on a
//     tie), a message above it is dropped, and a Proposal is never evicted
//     by a non-Proposal of the same view;
//   - unverified entries: at most MaxFutureUnverified, the lowest view
//     evicted, never a verified entry;
//   - all entries: at most MaxFutureMessages, the lowest-view unverified
//     entry evicted first, then the lowest-view verified one (an
//     unverified newcomer is dropped instead).
//
// A Proposal copy chosen as a cap victim is evicted through
// evictFutureEntry, which keeps every root of its group or removes the
// whole group. Each step only removes; the entry is appended once at the
// end. Reports whether it was admitted. Caller must hold e.mu.
func (e *ConsensusEngine) admitFutureMsg(entry futureMsg) bool {
	buf := func() []futureMsg { return e.futureMsgBuffer }
	prop, isProp := entry.msg.Payload.(*Proposal)
	isProp = isProp && entry.verified
	inGroup := func(fm futureMsg) bool {
		p, ok := fm.msg.Payload.(*Proposal)
		return isProp && ok && fm.verified && fm.sender == entry.sender && fm.view == entry.view && p.BlockHash == prop.BlockHash
	}
	group := func() []int {
		var g []int
		for i, fm := range buf() {
			if inGroup(fm) {
				g = append(g, i)
			}
		}
		return g
	}
	if g := group(); len(g) >= maxFutureProposalCopies {
		victim := e.proposalCopyVictim(g, prop)
		if victim < 0 {
			log.Debug("hotstuff: future proposal copy dropped, the kept copies rank higher or hold every root",
				"view", entry.view, "justifyView", prop.JustifyQC.View)
			return false
		}
		e.removeFutureMsgAt(victim)
	}
	if entry.verified {
		held, highIdx := 0, -1
		for i, fm := range buf() {
			if !fm.verified || fm.sender != entry.sender {
				continue
			}
			held++
			if highIdx < 0 || futureCapRanksBefore(fm, buf()[highIdx]) {
				highIdx = i
			}
		}
		if held >= MaxFutureMessagesPerSender {
			victim := buf()[highIdx]
			if entry.view > victim.view ||
				(entry.view == victim.view && victim.msg.Type == MsgProposal && entry.msg.Type != MsgProposal) {
				log.Debug("hotstuff: future message dropped, sender at its buffer cap",
					"sender", entry.sender, "view", entry.view, "held", held)
				return false
			}
			if inGroup(victim) {
				// The victim is a copy of the newcomer's own proposal: the
				// copy rule decides, so no root of the group is lost.
				v := e.proposalCopyVictim(group(), prop)
				if v < 0 {
					log.Debug("hotstuff: future proposal copy dropped at the sender cap", "view", entry.view)
					return false
				}
				e.removeFutureMsgAt(v)
			} else {
				e.evictFutureEntry(highIdx)
			}
		}
	} else {
		n, low := 0, -1
		for i, fm := range buf() {
			if fm.verified {
				continue
			}
			n++
			if low < 0 || fm.view < buf()[low].view {
				low = i
			}
		}
		if n >= MaxFutureUnverified {
			e.removeFutureMsgAt(low)
		}
	}
	if len(buf()) >= MaxFutureMessages {
		lowU, lowV := -1, -1
		for i, fm := range buf() {
			if !fm.verified && (lowU < 0 || fm.view < buf()[lowU].view) {
				lowU = i
			}
			if fm.verified && !inGroup(fm) && (lowV < 0 || fm.view < buf()[lowV].view) {
				lowV = i
			}
		}
		switch {
		case lowU >= 0:
			e.removeFutureMsgAt(lowU)
		case entry.verified && lowV >= 0:
			e.evictFutureEntry(lowV)
		default:
			log.Debug("hotstuff: future message dropped, buffer full of verified entries", "view", entry.view)
			return false
		}
	}
	e.futureMsgBuffer = append(e.futureMsgBuffer, entry)
	return true
}

// futureCapRanksBefore reports whether a is evicted before b at a sender's
// cap: the higher view first; on a tie a non-Proposal before a Proposal,
// and between Proposal copies the lower-ranked one (copyLess).
func futureCapRanksBefore(a, b futureMsg) bool {
	if a.view != b.view {
		return a.view > b.view
	}
	aProp, bProp := a.msg.Type == MsgProposal, b.msg.Type == MsgProposal
	if aProp != bProp {
		return !aProp
	}
	if aProp {
		return copyLess(a.msg.Payload.(*Proposal), b.msg.Payload.(*Proposal))
	}
	return false
}

// copyLess reports whether copy a of a signed Proposal ranks below copy b
// by their unsigned certificates, all verified on arrival: the lower
// justify view; for the same justify view and the same TxRootHash, an
// absent or lower PrepareQC (a tie-break only: the leader's genuine copy
// usually carries none).
func copyLess(a, b *Proposal) bool {
	if a.JustifyQC.View != b.JustifyQC.View {
		return a.JustifyQC.View < b.JustifyQC.View
	}
	if a.TxRootHash != b.TxRootHash {
		return false
	}
	return prepareRank(a) < prepareRank(b)
}

func prepareRank(p *Proposal) uint64 {
	if p.PrepareQC == nil {
		return 0
	}
	return uint64(p.PrepareQC.View) + 1
}

// redundantCopy returns, among the copies at the buffer indices group, the
// lowest-ranked copy whose TxRootHash at least one other copy shares, or
// -1 when every root is held by one copy. Caller must hold e.mu.
func (e *ConsensusEngine) redundantCopy(group []int) int {
	roots := map[types.Hash]int{}
	for _, i := range group {
		roots[e.futureMsgBuffer[i].msg.Payload.(*Proposal).TxRootHash]++
	}
	low := -1
	for _, i := range group {
		q := e.futureMsgBuffer[i].msg.Payload.(*Proposal)
		if roots[q.TxRootHash] < 2 {
			continue
		}
		if low < 0 || copyLess(q, e.futureMsgBuffer[low].msg.Payload.(*Proposal)) {
			low = i
		}
	}
	return low
}

// proposalCopyVictim picks the copy (a buffer index) to evict from the
// copies group of one signed Proposal so that p can enter, or -1 to drop
// p. Rules, in order:
//  1. Some root is held by two or more copies: the victim is the
//     lowest-ranked such copy (copyLess), so the last kept copy of a root
//     is not evicted when the copies rank alike. p with a root no copy
//     carries always takes it; p with a kept root takes it only if it
//     ranks above it.
//  2. Every root is held once: the justify view decides, since it is
//     rankable at ingress (one QC per view). The copy with the lowest
//     justify view is evicted if p's justify view is strictly higher;
//     otherwise p is dropped. The genuine copy therefore enters unless all
//     kept copies carry a justify at least as high, and copies carrying
//     the genuine justify are voted (differing roots cancel the DA
//     expectation at replay, processProposal).
//
// Caller must hold e.mu.
func (e *ConsensusEngine) proposalCopyVictim(group []int, p *Proposal) int {
	victim := e.redundantCopy(group)
	if victim < 0 {
		low := -1
		for _, i := range group {
			if low < 0 || e.futureMsgBuffer[i].msg.Payload.(*Proposal).JustifyQC.View <
				e.futureMsgBuffer[low].msg.Payload.(*Proposal).JustifyQC.View {
				low = i
			}
		}
		if low >= 0 && p.JustifyQC.View > e.futureMsgBuffer[low].msg.Payload.(*Proposal).JustifyQC.View {
			return low
		}
		return -1
	}
	for _, i := range group {
		if e.futureMsgBuffer[i].msg.Payload.(*Proposal).TxRootHash == p.TxRootHash {
			if !copyLess(e.futureMsgBuffer[victim].msg.Payload.(*Proposal), p) {
				return -1
			}
			break
		}
	}
	return victim
}

// evictFutureEntry removes the cap victim at i. A Proposal copy is
// replaced by its group's redundant copy (redundantCopy) when there is
// one; otherwise the whole group goes, so no group is left without one of
// its roots. Caller must hold e.mu.
func (e *ConsensusEngine) evictFutureEntry(i int) {
	fm := e.futureMsgBuffer[i]
	p, ok := fm.msg.Payload.(*Proposal)
	if !ok || !fm.verified {
		e.removeFutureMsgAt(i)
		return
	}
	var group []int
	for j, o := range e.futureMsgBuffer {
		if q, ok := o.msg.Payload.(*Proposal); ok && o.verified && o.sender == fm.sender && o.view == fm.view && q.BlockHash == p.BlockHash {
			group = append(group, j)
		}
	}
	if len(group) > 1 {
		if v := e.redundantCopy(group); v >= 0 {
			e.removeFutureMsgAt(v)
			return
		}
	}
	for k := len(group) - 1; k >= 0; k-- {
		e.removeFutureMsgAt(group[k])
	}
}

// removeFutureMsgAt removes the buffer entry at i. Caller must hold e.mu.
func (e *ConsensusEngine) removeFutureMsgAt(i int) {
	buf := e.futureMsgBuffer
	copy(buf[i:], buf[i+1:])
	buf[len(buf)-1] = futureMsg{}
	e.futureMsgBuffer = buf[:len(buf)-1]
}

// futureBufferBoundsErr checks the future buffer's bounds: in all at most
// MaxFutureMessages, at most MaxFutureUnverified unverified, at most
// MaxFutureMessagesPerSender verified entries per sender and at most
// maxFutureProposalCopies copies of one signed Proposal. Caller must hold
// e.mu.
func (e *ConsensusEngine) futureBufferBoundsErr() error {
	if n := len(e.futureMsgBuffer); n > MaxFutureMessages {
		return fmt.Errorf("future buffer holds %d, above %d", n, MaxFutureMessages)
	}
	unverified := 0
	perSender := map[ValidatorIndex]int{}
	type ident struct {
		view   ViewNumber
		sender ValidatorIndex
		block  types.Hash
	}
	copies := map[ident]int{}
	for _, fm := range e.futureMsgBuffer {
		if !fm.verified {
			unverified++
			continue
		}
		perSender[fm.sender]++
		if p, ok := fm.msg.Payload.(*Proposal); ok {
			copies[ident{fm.view, fm.sender, p.BlockHash}]++
		}
	}
	if unverified > MaxFutureUnverified {
		return fmt.Errorf("future buffer holds %d unverified, above %d", unverified, MaxFutureUnverified)
	}
	for s, n := range perSender {
		if n > MaxFutureMessagesPerSender {
			return fmt.Errorf("sender %d holds %d future messages, above %d", s, n, MaxFutureMessagesPerSender)
		}
	}
	for id, n := range copies {
		if n > maxFutureProposalCopies {
			return fmt.Errorf("proposal %x at view %d holds %d copies, above %d", id.block[:4], id.view, n, maxFutureProposalCopies)
		}
	}
	return nil
}

// futureMsgHash is the block hash a future message is about (zero for a
// Timeout), part of the duplicate key (type, view, sender, hash) of a
// non-Proposal message.
func futureMsgHash(msg ConsensusMsg) types.Hash {
	switch p := msg.Payload.(type) {
	case *Proposal:
		return p.BlockHash
	case *Vote:
		return p.BlockHash
	case *CommitVote:
		return p.BlockHash
	case *PrepareQCMsg:
		return p.BlockHash
	}
	return types.Hash{}
}

// ViewTiming tracks per-view timing for latency diagnostics. Which fields are
// populated depends on this node's role in the view — see Phases() in
// view_timing.go for the derived per-stage durations.
//
//	ViewStart        every node: the view was entered (advanceToView).
//	ProposalSent     LEADER only: proposal broadcast (proposeBlock). The gap
//	                 from ViewStart is the wait for the miner's sealed block.
//	ProposalReceived FOLLOWER only: proposal verified and accepted
//	                 (processProposal), before execution is requested.
//	VoteSent         FOLLOWER only: Round 1 prepare vote sent (sendVote). Under
//	                 import-gated voting this trails ProposalReceived by the
//	                 local execution/import time. The leader self-votes inside
//	                 proposeBlock and so never sets this.
//	PrepareQCFormed  LEADER only: quorum of Round 1 votes reached
//	                 (tryFormPrepareQC), together with PrepareVoteCount.
//	CommitVoteSent   FOLLOWER only: Round 2 commit vote sent (processPrepareQC).
//	CommitQCFormed   every node: the block committed — leader via
//	                 tryFormCommitQC (also sets CommitVoteCount), follower via
//	                 processDecide (leaves CommitVoteCount at 0).
type ViewTiming struct {
	View             ViewNumber
	ViewStart        time.Time
	ProposalSent     *time.Time
	ProposalReceived *time.Time
	VoteSent         *time.Time
	PrepareQCFormed  *time.Time
	CommitVoteSent   *time.Time
	CommitQCFormed   *time.Time
	PrepareVoteCount uint32
	CommitVoteCount  uint32

	// S75 additions (docs/QS_WIN2_RESIDUAL.md): BlockHash correlates this
	// view's timing with the miner's "miner: block timeline" line.
	// FirstPrepareVoteAt is LEADER only: the first Round 1 vote matching the
	// collector's block hash (processVote), distinct from PrepareQCFormed
	// (the quorum-completing moment) -- the gap between the two is the
	// vote-fan-in tail. BlockExecuted is FOLLOWER only: the own-import that
	// satisfies the current view's pending proposal (onBlockImported).
	BlockHash          types.Hash
	FirstPrepareVoteAt *time.Time
	BlockExecuted      *time.Time

	// Contention is S14's vote-path timing accumulator (diagnostic only,
	// N42_CONTENTION_DIAG=1; see contentionStamps in view_timing.go). It
	// rides along with ViewTiming so it resets/snapshots/publishes exactly
	// where the timestamps above already do, with no separate plumbing.
	Contention contentionStamps
}

func newViewTiming(view ViewNumber) ViewTiming {
	return ViewTiming{View: view, ViewStart: time.Now()}
}

// NewConsensusEngine creates a new HotStuff-2 consensus engine.
func NewConsensusEngine(
	myIndex ValidatorIndex,
	secretKey common.SecretKey,
	validatorSet *ValidatorSet,
	baseTimeoutMs, maxTimeoutMs uint64,
	outputCh chan<- EngineOutput,
) *ConsensusEngine {
	return NewConsensusEngineWithEpochManager(
		myIndex, secretKey,
		NewEpochManager(validatorSet),
		baseTimeoutMs, maxTimeoutMs,
		outputCh,
	)
}

// NewConsensusEngineWithEpochManager creates a new engine with an EpochManager.
func NewConsensusEngineWithEpochManager(
	myIndex ValidatorIndex,
	secretKey common.SecretKey,
	epochManager *EpochManager,
	baseTimeoutMs, maxTimeoutMs uint64,
	outputCh chan<- EngineOutput,
) *ConsensusEngine {
	e := &ConsensusEngine{
		good:                      newGoodChecks(),
		named:                     newNamedBlocks(),
		myIndex:                   myIndex,
		secretKey:                 secretKey,
		epochManager:              epochManager,
		roundState:                NewRoundState(),
		pacemaker:                 NewPacemaker(baseTimeoutMs, maxTimeoutMs),
		outputCh:                  outputCh,
		importedBlocks:            make(map[types.Hash]bool),
		notDurable:                make(map[types.Hash]bool),
		executedBlocks:            make(map[types.Hash]bool),
		importedParents:           make(map[types.Hash]types.Hash),
		checkedBlocks:             make(map[types.Hash]bool),
		pendingProposals:          make(map[ViewNumber]types.Hash),
		pendingJustifyBlocks:      make(map[ViewNumber]types.Hash),
		equivocationTracker:       make(map[ValidatorIndex]types.Hash),
		commitEquivocationTracker: make(map[ValidatorIndex]types.Hash),
		equivocationSigs:          make(map[ValidatorIndex][]byte),
		commitEquivocationSigs:    make(map[ValidatorIndex][]byte),
		olderCommits:              make(map[types.Hash]bool),
		futureMsgBuffer:           make([]futureMsg, 0),
		futureTimeouts:            make(map[ValidatorIndex]*TimeoutMessage),
		certCache:                 newVerifiedCertCache(verifiedCertCacheSize),
	}
	// Seed the first view's timing from the round state so the very first
	// committed view is reported under its real view number.
	e.viewTiming = newViewTiming(e.roundState.CurrentView())
	e.roundState.shareLock(&e.lockHint)
	e.roundState.shareCommitted(&e.committedHint)
	e.viewHint.Store(e.roundState.CurrentView())
	e.reconfigMgr = NewReconfigurationManager(epochManager)
	e.syncPacemakerCommittee()
	return e
}

// syncPacemakerCommittee hands the current validator-set size to the
// pacemaker, whose backoff group (AM33) derives from it.
func (e *ConsensusEngine) syncPacemakerCommittee() {
	if e.epochManager == nil {
		return
	}
	if vs := e.epochManager.CurrentValidatorSet(); vs != nil {
		e.pacemaker.SetCommitteeSize(int(vs.Len()))
	}
}

// resetPacemaker restarts the view timer for view with the current
// consecutive-timeout count and committee size.
func (e *ConsensusEngine) resetPacemaker(view ViewNumber) {
	e.syncPacemakerCommittee()
	e.pacemaker.ResetForView(view, e.timerTimeouts(view))
}

// WithRecoveredState creates an engine with recovered state from a persisted snapshot.
func WithRecoveredState(
	myIndex ValidatorIndex,
	secretKey common.SecretKey,
	epochManager *EpochManager,
	baseTimeoutMs, maxTimeoutMs uint64,
	outputCh chan<- EngineOutput,
	recoveredView ViewNumber,
	lockedQC, lastCommittedQC QuorumCertificate,
	consecutiveTimeouts uint32,
) *ConsensusEngine {
	if consecutiveTimeouts > MaxRecoveredConsecutiveTimeouts {
		log.Warn("recovered consecutive_timeouts exceeded sanity limit, capping",
			"original", consecutiveTimeouts, "capped", MaxRecoveredConsecutiveTimeouts)
		consecutiveTimeouts = MaxRecoveredConsecutiveTimeouts
	}

	e := &ConsensusEngine{
		good:                      newGoodChecks(),
		named:                     newNamedBlocks(),
		myIndex:                   myIndex,
		secretKey:                 secretKey,
		epochManager:              epochManager,
		roundState:                RoundStateFromSnapshot(recoveredView, lockedQC, lastCommittedQC, consecutiveTimeouts),
		pacemaker:                 NewPacemaker(baseTimeoutMs, maxTimeoutMs),
		outputCh:                  outputCh,
		importedBlocks:            make(map[types.Hash]bool),
		notDurable:                make(map[types.Hash]bool),
		executedBlocks:            make(map[types.Hash]bool),
		importedParents:           make(map[types.Hash]types.Hash),
		checkedBlocks:             make(map[types.Hash]bool),
		pendingProposals:          make(map[ViewNumber]types.Hash),
		pendingJustifyBlocks:      make(map[ViewNumber]types.Hash),
		equivocationTracker:       make(map[ValidatorIndex]types.Hash),
		commitEquivocationTracker: make(map[ValidatorIndex]types.Hash),
		equivocationSigs:          make(map[ValidatorIndex][]byte),
		commitEquivocationSigs:    make(map[ValidatorIndex][]byte),
		olderCommits:              make(map[types.Hash]bool),
		futureMsgBuffer:           make([]futureMsg, 0),
		futureTimeouts:            make(map[ValidatorIndex]*TimeoutMessage),
		certCache:                 newVerifiedCertCache(verifiedCertCacheSize),
	}
	e.viewTiming = newViewTiming(e.roundState.CurrentView())
	e.roundState.shareLock(&e.lockHint)
	e.roundState.shareCommitted(&e.committedHint)
	e.viewHint.Store(e.roundState.CurrentView())
	e.reconfigMgr = NewReconfigurationManager(epochManager)
	e.syncPacemakerCommittee()
	return e
}

// Public accessors

func (e *ConsensusEngine) CurrentView() ViewNumber {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.roundState.CurrentView()
}

func (e *ConsensusEngine) CurrentPhase() Phase {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.roundState.Phase()
}

func (e *ConsensusEngine) Pacemaker() *Pacemaker {
	return e.pacemaker
}

// MyIndex returns this validator's index in the current validator set.
func (e *ConsensusEngine) MyIndex() ValidatorIndex {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.myIndex
}

// NonMemberIndex marks a node whose signer is not in the active validator set:
// a brand-new validator not yet added via reconfig, or one that was removed.
// Such a node still imports blocks and processes consensus messages (so its view
// advances and it can detect being added at an epoch boundary) but never
// proposes, votes, or times out. IsLeader compares against a real index and so
// is always false for it; GetAddress must never be called with it (use myAddr).
const NonMemberIndex ValidatorIndex = ^ValidatorIndex(0)

// isMember reports whether this node is in the active validator set (holds the
// engine lock via its callers). Participation gates (vote, commit-vote, timeout)
// check this so observer/removed nodes stay silent until reconfig activates them.
func (e *ConsensusEngine) isMember() bool { return e.myIndex != NonMemberIndex }

// SetSelfAddress records this node's own validator address. Required so an
// observer/removed node (myIndex==NonMemberIndex) can find itself in a newly
// applied set at an epoch boundary, where it cannot index the current set.
func (e *ConsensusEngine) SetSelfAddress(addr types.Address) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.myAddr = addr
}

// RestoreState restores persisted consensus state for crash recovery.
// Must only be called before the engine starts processing events.
// It never moves the view backwards and never lowers the lock or the last
// committed QC: each is the higher (by view) of the engine's and the
// persisted one. c is the persisted one.
func (e *ConsensusEngine) RestoreState(view ViewNumber, lockedQC, committedQC QuorumCertificate, consecutiveTimeouts uint32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	prevTimeoutView := e.roundState.HighestTimeoutView()
	prevVoted, prevVotedHash, prevCommitVoted, prevCommitVotedHash := e.roundState.VoteCommitments()
	diskLock, diskCommitted := lockedQC.Clone(), committedQC.Clone()
	if cur := e.roundState.CurrentView(); cur > view {
		view = cur
	}
	if cur := e.roundState.LockedQC(); cur.View > lockedQC.View {
		lockedQC = cur.Clone()
	}
	if cur := e.roundState.LastCommittedQC(); cur.View > committedQC.View {
		committedQC = cur.Clone()
	}
	e.roundState = RoundStateFromSnapshot(view, lockedQC, committedQC, consecutiveTimeouts)
	e.nameByCert(&lockedQC) // this member's own journal
	e.nameByCert(&committedQC)
	e.roundState.shareLock(&e.lockHint)
	e.roundState.shareCommitted(&e.committedHint)
	e.roundState.RecordTimeoutView(prevTimeoutView) // E7a: never lowered
	// AM48 5a': the vote watermarks held in memory survive the new round
	// state; RestoreVoteCommitments then only raises them.
	e.roundState.RestoreVoteCommitments(prevVoted, prevVotedHash, prevCommitVoted, prevCommitVotedHash)
	e.viewHint.Store(e.roundState.CurrentView())
	e.ownCerts.restored = max(lockedQC.View, committedQC.View)
	e.raisePersistedLock(&diskLock) // it came from disk
	e.raisePersistedCommitted(&diskCommitted)
	// AM33: c is restored from the snapshot, but the first view timer after a
	// restart is base_eff; later arms use timeout(c). AM46a: on profile 1 it
	// is max(now + base_eff, anchor + m(0)), anchored at the restart time.
	e.syncPacemakerCommittee()
	e.armAnchored(view, 0)
	e.viewTiming = newViewTiming(view)
	// Align the epoch counter with the recovered view. A mid-chain restart with
	// epochs enabled would otherwise leave currentEpoch at 0 while the view is far
	// ahead, decoupling historicalSets keys from ValidatorSetForView lookups.
	if e.epochManager.SeedCurrentEpoch(uint64(view)) && e.myAddr != (types.Address{}) {
		// A restored staged set was activated: re-derive this node's index.
		if idx := e.epochManager.CurrentValidatorSet().FindByAddress(e.myAddr); idx >= 0 {
			e.myIndex = ValidatorIndex(idx)
			e.removed = false
		} else {
			e.myIndex = NonMemberIndex
			e.removed = true
		}
	}
}

// RestoreEntryCertificates reinstates the journalled entry certificates
// (V14-1): the TC becomes the highest TC held, the JC the join certificate
// held, so the invariant (a QC, TC or JC with enter() >= w for every view w
// this node signed in) survives the restart and V14-1 reports them. Never
// lowers either. A certificate that does not verify is dropped and reported
// (tcDropped, jcDropped): the highest TC is re-sent and journalled, and an
// older binary recorded a non-advancing TC without verifying it. Must only
// be called before the engine starts processing events.
func (e *ConsensusEngine) RestoreEntryCertificates(tc *TimeoutCertificate, jc *JoinCertificate) (tcDropped, jcDropped bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if tc != nil {
		if err := e.verifyEntryTCLocked(tc); err != nil {
			log.Warn("hotstuff: journalled entry TC dropped, it does not verify", "tcView", tc.View, "err", err)
			tcDropped = true
		} else {
			e.roundState.UpdateHighestTC(tc)
		}
	}
	if jc != nil {
		if err := e.verifyEntryJCLocked(jc); err != nil {
			log.Warn("hotstuff: journalled entry JC dropped, it does not verify", "jcView", jc.View(), "err", err)
			jcDropped = true
		} else {
			e.keepJoinCertLocked(jc)
		}
	}
	return tcDropped, jcDropped
}

// verifyEntryTCLocked verifies a journalled entry TC as a SyncInfo TC.
// Caller must hold e.mu.
func (e *ConsensusEngine) verifyEntryTCLocked(tc *TimeoutCertificate) error {
	if tc.View == 0 || !certViewValid(tc.View) {
		return &InvalidTCError{View: tc.View, Reason: errCertViewOverflow}
	}
	return e.verifySyncInfoTC(tc)
}

// verifyEntryJCLocked verifies a journalled entry JC (H2-v4 timeout
// domain) against the profile-1 set, or elsewhere the current set. A chain
// without an H2-v4 identity forms no JC, so there none verifies. Caller
// must hold e.mu.
func (e *ConsensusEngine) verifyEntryJCLocked(jc *JoinCertificate) error {
	if e.h2V4Identity == nil {
		return errors.New("join certificate without an H2-v4 identity")
	}
	vs := e.p1Set
	if vs == nil {
		vs = e.validatorSet()
	}
	return VerifyJC(*e.h2V4Identity, vs, jc)
}

// EntryCertificateFailures reports which entry certificates of st do not
// verify (the checks of RestoreEntryCertificates, RestoreEntryQC and
// restoreUndecidedCommit).
func (e *ConsensusEngine) EntryCertificateFailures(st *ConsensusState) (tc, jc, qc, undecided bool) {
	if st == nil {
		return false, false, false, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	tc = st.EntryTC != nil && e.verifyEntryTCLocked(st.EntryTC) != nil
	jc = st.EntryJC != nil && e.verifyEntryJCLocked(st.EntryJC) != nil
	qc = st.EntryQC != nil && e.verifyEmbeddedQC(st.EntryQC) != nil
	undecided = st.UndecidedCommit != nil && !e.verifiedCommitQC(st.UndecidedCommit)
	return tc, jc, qc, undecided
}

// RestoreEntryQC reinstates the journalled entry QC (V14-1) as the entry
// QC held, for enter() and V14-1 reports. It does not touch the lock.
// Never lowers it. A QC that does not verify (in either signing domain,
// as every embedded QC) is dropped and reported. Must only be called
// before the engine starts processing events.
func (e *ConsensusEngine) RestoreEntryQC(qc *QuorumCertificate) (dropped bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if qc == nil {
		return false
	}
	if err := e.verifyEmbeddedQC(qc); err != nil {
		log.Warn("hotstuff: journalled entry QC dropped, it does not verify", "qcView", qc.View, "err", err)
		return true
	}
	e.keepEntryQCLocked(qc)
	return false
}

// keepEntryQCLocked keeps qc as the entry QC held when it is above the
// one held. Caller must hold e.mu.
func (e *ConsensusEngine) keepEntryQCLocked(qc *QuorumCertificate) {
	if qc != nil && qc.View > 0 && (e.entryQC == nil || qc.View > e.entryQC.View) {
		c := qc.Clone()
		e.entryQC = &c
	}
}

// keepJoinCertLocked keeps jc as the join certificate held when it is above
// the one held. Caller must hold e.mu.
func (e *ConsensusEngine) keepJoinCertLocked(jc *JoinCertificate) {
	if jc != nil && (e.joinCert == nil || jc.View() > e.joinCert.View()) {
		e.joinCert = jc.Clone()
	}
}

// MarkImportedOnRecovery records a block that is applied locally when the
// engine recovers (the committed head) as imported. Must only be called
// before the engine starts processing events.
func (e *ConsensusEngine) MarkImportedOnRecovery(blockHash, parentHash types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rememberImported(blockHash, parentHash)
}

// MarkAppliedHeadOnRecovery is MarkImportedOnRecovery for the block of the
// applied marker: its mark is also kept from eviction.
func (e *ConsensusEngine) MarkAppliedHeadOnRecovery(m appliedMark) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.noteAppliedHead(m)
}

// RestoreVoteCommitments reinstates the journalled vote commitments after a
// restart. It must run on EVERY startup that finds a persisted record — not
// only when the recovered view is ahead — because the double-vote guard is what
// stops a node from casting a second, conflicting vote in a view it already
// voted in before the restart. Must only be called before the engine starts
// processing events.
func (e *ConsensusEngine) RestoreVoteCommitments(votedView ViewNumber, votedHash types.Hash, commitVotedView ViewNumber, commitVotedHash types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roundState.RestoreVoteCommitments(votedView, votedHash, commitVotedView, commitVotedHash)
	if e.p1Set != nil {
		e.named.add(votedHash, votedView, false)
		e.named.add(commitVotedHash, commitVotedView, true) // voted on its PrepareQC
	}
	if votedView > e.restoredVotedView {
		e.restoredVotedView, e.restoredVotedHash = votedView, votedHash
	}
}

// RestoreHighestTimeoutView reinstates the journalled highest timed-out view
// (E7a) after a restart, so no vote is cast in a view this node timed out in
// before the restart. Never lowers it. Must only be called before the engine
// starts processing events.
func (e *ConsensusEngine) RestoreHighestTimeoutView(view ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roundState.RecordTimeoutView(view)
	if view > e.journalledTimeoutView {
		e.journalledTimeoutView = view // it came from disk
	}
}

func (e *ConsensusEngine) ValidatorCount() uint32 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.validatorSet().Len()
}

func (e *ConsensusEngine) EpochManager() *EpochManager {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epochManager
}

// ValidatorSetForView returns the correct validator set for verifying QCs at the given view.
func (e *ConsensusEngine) ValidatorSetForView(view ViewNumber) *ValidatorSet {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epochManager.ValidatorSetForView(uint64(view))
}

// ResolveQCValidatorSet is the locked, exported form of resolveQCValidatorSet for
// out-of-engine callers (e.g. header/sync QC verification in the adapter). It
// size-matches the certificate's signer bitmap against known sets so verification
// stays correct across an epoch-boundary validator-set change.
func (e *ConsensusEngine) ResolveQCValidatorSet(view ViewNumber, bitmapLen int) *ValidatorSet {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.resolveQCValidatorSet(view, bitmapLen)
}

// StagedEpochInfoSafe returns staged epoch info under the engine lock.
func (e *ConsensusEngine) StagedEpochInfoSafe() (uint64, []ValidatorInfo, uint32, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epochManager.StagedEpochInfo()
}

// CurrentEpochInfoSafe returns the active validator set's epoch, members and fault
// tolerance under the engine lock, for persisting the reconfigured set so it
// survives a restart.
func (e *ConsensusEngine) CurrentEpochInfoSafe() (uint64, []ValidatorInfo, uint32, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epochManager.CurrentEpochInfo()
}

// RestoreValidatorSet restores a persisted active validator set after a restart and
// re-derives this node's own index in it: a node still in the set resumes as a
// member, one dropped from it becomes an observer. Without this a restarted node
// falls back to the genesis set and cannot verify QCs from the reconfigured set.
// A fixed (profile-1) set refuses a differing record; the error must stop
// start-up.
func (e *ConsensusEngine) RestoreValidatorSet(epoch uint64, validators []ValidatorInfo, f uint32) error {
	return e.RestoreValidatorRecord(epoch, validators, f, true)
}

// RestoreValidatorRecord is RestoreValidatorSet for a persisted record that
// states whether its epoch is the set's activation epoch (AM50 F1).
func (e *ConsensusEngine) RestoreValidatorRecord(epoch uint64, validators []ValidatorInfo, f uint32, activation bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.epochManager.RestoreActiveRecord(epoch, validators, f, activation); err != nil {
		return err
	}
	if idx := e.epochManager.CurrentValidatorSet().FindByAddress(e.myAddr); idx >= 0 {
		e.myIndex = ValidatorIndex(idx)
		e.removed = false
	} else {
		e.myIndex = NonMemberIndex
		e.removed = true
	}
	log.Info("hotstuff: restored active validator set after restart",
		"epoch", epoch, "validators", len(validators), "myIndex", e.myIndex)
	return nil
}

// RestoreStagedSet re-stages a validator set that was committed but not yet
// activated before a restart, so the node still activates it at the next epoch
// boundary. Complements RestoreValidatorSet (active set) on recovery.
func (e *ConsensusEngine) RestoreStagedSet(validators []ValidatorInfo, f uint32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.epochManager.StageNextEpoch(validators, f)
	log.Info("hotstuff: restored staged validator set after restart", "validators", len(validators))
}

// RestoreStagedEpoch re-stages a persisted staged set for the epoch its
// record names (AM50 F2); see EpochManager.RestoreStagedEpoch.
func (e *ConsensusEngine) RestoreStagedEpoch(epoch uint64, validators []ValidatorInfo, f uint32) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.epochManager.RestoreStagedEpoch(epoch, validators, f)
	log.Info("hotstuff: restored staged validator set after restart", "epoch", epoch, "validators", len(validators))
}

// ActiveSetInfoSafe is EpochManager.ActiveSetInfo under the engine lock.
func (e *ConsensusEngine) ActiveSetInfoSafe() (uint64, []ValidatorInfo, uint32, bool, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epochManager.ActiveSetInfo()
}

// PreStageFromScheduleSafe stages the next epoch under the engine lock.
func (e *ConsensusEngine) PreStageFromScheduleSafe(schedule *EpochSchedule) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epochManager.PreStageFromSchedule(schedule)
}

func (e *ConsensusEngine) IsCurrentLeader() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.isLeader(e.myIndex, e.roundState.CurrentView(), e.validatorSet())
}

// BuildView is the view a block built now will be proposed in: the current
// view when this node leads it, otherwise the next view when this node leads
// that one, otherwise the current view. A cross-view speculative build
// (OutputSpeculativeBuild) runs during the view before the one its block is
// proposed in, so stamping the current view there would name a view this node
// does not lead. Profile 1 checks the header's view against its coinbase (B2),
// and every follower refused such a block. A leader of both views (tenure
// above one) builds for the next one when parent is the block it proposed in
// the current view: such a child is justified by that view's QC, and its
// header view must be above the justify view (AM38 item 6).
func (e *ConsensusEngine) BuildView(parent types.Hash) ViewNumber {
	e.mu.Lock()
	defer e.mu.Unlock()
	v := e.roundState.CurrentView()
	if e.isLeader(e.myIndex, v, e.validatorSet()) {
		if own, voted := e.roundState.VotedHashInView(v); !voted || own != parent {
			return v
		}
	}
	if e.isLeader(e.myIndex, v+1, e.validatorSetForView(v+1)) {
		return v + 1
	}
	return v
}

// LeaderForView resolves a leader under this engine's immutable chain rule.
// The supplied validator set may be current or historical.
func (e *ConsensusEngine) LeaderForView(view ViewNumber, vs *ValidatorSet) ValidatorIndex {
	return LeaderForViewWithTenure(view, vs, e.leaderTenure)
}

// LeadsView reports whether this node is the leader of view.
func (e *ConsensusEngine) LeadsView(view ViewNumber) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.isLeader(e.myIndex, view, e.validatorSetForView(view))
}

// SetRotateOnTimeout configures the rotate-on-timeout chain rule: from the
// given TC view on, a timeout moves to the next leader-tenure window. Must
// be called before the engine starts (consensus-critical, like the tenure).
func (e *ConsensusEngine) SetRotateOnTimeout(enabled bool, fromView ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rotateOnTimeout = enabled
	e.rotateOnTimeoutFrom = fromView
}

// viewAfterTC is the view entered on a TC for tcView under this engine's
// chain rule (ViewAfterTimeout with the configured activation).
func (e *ConsensusEngine) viewAfterTC(tcView ViewNumber) ViewNumber {
	rotate := e.rotateOnTimeout && tcView >= e.rotateOnTimeoutFrom
	var epochLength uint64
	if e.epochManager != nil {
		epochLength = e.epochManager.EpochLength()
	}
	return ViewAfterTimeout(tcView, e.leaderTenure, epochLength, rotate)
}

// enterRuleLocked is this engine's view-entry rule (V14-1 tenure
// amendment): the same tenure, epoch length and rotation viewAfterTC uses.
// Caller must hold e.mu (or own the engine before it starts).
func (e *ConsensusEngine) enterRuleLocked() EnterRule {
	var epochLength uint64
	if e.epochManager != nil {
		epochLength = e.epochManager.EpochLength()
	}
	return EnterRule{Tenure: e.leaderTenure, EpochLength: epochLength, Rotate: e.rotateOnTimeout, RotateFrom: e.rotateOnTimeoutFrom}
}

// EnterRule returns the engine's view-entry rule (see enterRuleLocked).
func (e *ConsensusEngine) EnterRule() EnterRule {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.enterRuleLocked()
}

func (e *ConsensusEngine) isLeader(index ValidatorIndex, view ViewNumber, vs *ValidatorSet) bool {
	return e.LeaderForView(view, vs) == index
}

func (e *ConsensusEngine) CurrentLeaderIndex() ValidatorIndex {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.LeaderForView(e.roundState.CurrentView(), e.validatorSet())
}

func (e *ConsensusEngine) LockedQC() QuorumCertificate {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.roundState.LockedQC().Clone()
}

func (e *ConsensusEngine) LastCommittedQC() QuorumCertificate {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.roundState.LastCommittedQC().Clone()
}

func (e *ConsensusEngine) ConsecutiveTimeouts() uint32 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.roundState.ConsecutiveTimeouts()
}

// ProcessEvent processes a consensus event (thread-safe).
func (e *ConsensusEngine) ProcessEvent(event ConsensusEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	// AM50 3a: re-check a lock kept unverified at restore before and after
	// every event (an event can stage or enter the epoch of its view); a
	// failed authoritative check stops this engine.
	e.recheckRestoreMarksLocked()
	if e.restoreHalt != nil {
		return e.restoreHalt
	}
	e.takeOwnCertLocked()
	defer e.tryEndAbstentionLocked() // after the re-check below
	defer e.recheckRestoreMarksLocked()
	// Note: an observer/removed node (myIndex==NonMemberIndex) is NOT blocked here.
	// It must process messages and imported blocks so its view advances and it can
	// detect being added at an epoch boundary. Participation is gated downstream:
	// onBlockReady via IsLeader, sendVote/sendCommitVote and the timeout paths via
	// isMember. This is what lets a brand-new validator bootstrap and a removed one
	// rejoin without a process restart.

	switch event.Type {
	case EventMessage:
		return e.processMessage(event.Msg, msgTiming{arrive: event.ReceivedAt, rx: event.RxAt, via: event.Via, from: event.From})
	case EventBlockReady:
		return e.onBlockReady(event.Hash, event.TxRootHash)
	case EventBlockImported:
		if event.CheckUnwinds && event.Unwinds != e.unwinds {
			return errUnwoundSinceProbe
		}
		if event.Executed {
			e.rememberExecuted(event.Hash)
		}
		e.noteAppliedHead(event.applied)
		return e.onBlockImportedAt(event.Hash, event.TxRootHash, event.ParentHash, event.PrePersist)
	case EventBlockChecked:
		return e.onBlockChecked(event.Hash, event.ParentHash)
	case EventBlockRejected:
		e.onBlockRejected(event.Hash)
		return nil
	case EventBlockHeaderKnown:
		return e.onBlockHeaderKnown(event.Hash, event.ParentHash, event.Number)
	default:
		return nil
	}
}

// OnTimeout handles a view timeout triggered by the pacemaker (thread-safe).
func (e *ConsensusEngine) OnTimeout() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	e.recheckRestoreMarksLocked() // AM50 3a, as in ProcessEvent
	if e.restoreHalt != nil {
		return e.restoreHalt
	}
	if !e.isMember() {
		return nil // observer/removed nodes do not drive timeouts
	}
	e.tryEndAbstentionLocked()
	return e.onTimeout()
}

// SetRemoved marks this engine as removed from the validator set.
func (e *ConsensusEngine) SetRemoved() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.removed = true
	e.pacemaker.Stop()
}

// IsRemoved returns whether this validator has been removed.
func (e *ConsensusEngine) IsRemoved() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.removed
}

// ConsensusEvent represents events fed into the consensus engine.
type ConsensusEvent struct {
	Type       ConsensusEventType
	Msg        ConsensusMsg
	Hash       types.Hash
	TxRootHash types.Hash // DA commitment: transaction root hash (Baby Raptr)
	ParentHash types.Hash // EventBlockImported / EventBlockChecked / EventBlockHeaderKnown: the block's parent (extends-check; zero = unknown, check skipped)
	Number     uint64     // EventBlockHeaderKnown: the block's own height, for logging only (extendsJustify never reads it)
	// PrePersist (AM35), EventBlockImported only: the block executed and
	// validated but its write is not yet durable (the blockchain's early
	// executed hook). The zero value means the notice follows a durable
	// write. A profile-1 commit vote waits for a durable notice; the prepare
	// vote does not.
	PrePersist bool
	// Executed, EventBlockImported only: this node executed and validated
	// the block itself (the blockchain's executed hook, NotifyBlockExecuted).
	// Never set for a notice derived from an applied marker or a stored
	// block. Profile 1 records it for the Round-1 execution gate.
	Executed bool
	// CheckUnwinds, EventBlockImported only: Unwinds is UnwindCount as read
	// before the sender's applied probe. An unwind since then may have
	// reverted the block after the probe, so the engine refuses the event
	// with errUnwoundSinceProbe and the sender probes again
	// (import_notice.go).
	CheckUnwinds bool
	Unwinds      uint64
	// applied, EventBlockImported only: the applied marker when the sender
	// probed (import_notice.go), whatever block the event is for.
	applied appliedMark
	// ReceivedAt is S14's diagnostic arrival stamp for an EventMessage: the
	// first line of the network handler (processGossipMessage), before
	// decode. Zero unless N42_CONTENTION_DIAG=1; every downstream contention
	// stamp is gated on it being non-zero, so leaving it unset costs nothing.
	ReceivedAt time.Time
	// RxAt is S17's diagnostic t_rx: the EARLIEST point this message's bytes
	// were in this process -- right after sub.Next() returns (gossip) or
	// right after the Rotor stream read completes (direct/relay) -- taken
	// BEFORE ReceivedAt (which is after snappy/RLP decode). Via names which
	// transport delivered THIS copy ("rotor" | "gossip"). Both zero/empty
	// unless N42_CONTENTION_DIAG=1.
	RxAt time.Time
	Via  string
	// From identifies the peer that delivered an EventMessage (the libp2p
	// peer.ID bytes), "" when there is none.
	From string
}

// msgTiming bundles S14/S17's diagnostic inbound timestamps for one
// consensus message as it flows from processMessage down to the process*
// handler that runs under e.mu -- a small value type instead of three
// separate parameters threaded through processMessage/dispatchMessage/
// processProposal/processVote/processCommitVote/processPrepareQC. Zero
// value (Arrive.IsZero()) means "not measured," which every recorder
// already checks.
type msgTiming struct {
	arrive time.Time // t_arrive (S14): first line of processGossipMessage, before decode
	rx     time.Time // t_rx (S17): earliest point the bytes were in-process
	via    string    // "rotor" | "gossip": which transport delivered THIS copy
	// from is the peer that delivered THIS copy ("" when none: locally
	// produced or test-injected). It is the gossip FORWARDER, not the author
	// (gossip carries no author), so nothing may be decided by it while
	// relays do not verify; the non-leader equivocation record only keeps it.
	from string
}

// ConsensusEventType identifies the type of consensus event.
type ConsensusEventType uint8

const (
	EventMessage       ConsensusEventType = 1
	EventBlockReady    ConsensusEventType = 2
	EventBlockImported ConsensusEventType = 3
	// EventBlockChecked: deferred execution -- the block's header carries this
	// node's result of its parent and its transactions are includable; the
	// vote no longer waits for the block's own import, only for the parent's.
	EventBlockChecked ConsensusEventType = 4
	// EventBlockRejected: the block failed validation on import; any
	// deferred-execution check evidence for it is withdrawn.
	EventBlockRejected ConsensusEventType = 5
	// EventBlockHeaderKnown (S31, docs/QS_BLOCK_TIME_BUDGET.md 6dg/6dh):
	// the block-push receive path has decoded (peeked, when the reader
	// allows it) this block's HEADER -- its parent hash is now known, well
	// before the (possibly 160k-transaction) body finishes decoding and
	// before CheckDeferredBlock's own per-transaction walk runs. This is
	// enough for extendsJustify (which only ever reads the parent hash) to
	// evaluate, so a two-phase Round 1 prepare vote can fire on it directly
	// -- Round 2's own execution guarantee (deferredAttested / the full
	// import gate) is completely unchanged and still waits for the real
	// check. Two-phase only: for import-gated (non-two-phase) voting the
	// event still records the parent (harmless, already-covered
	// bookkeeping) but never by itself unlocks a vote.
	EventBlockHeaderKnown ConsensusEventType = 6
)

// Internal helpers

func (e *ConsensusEngine) validatorSet() *ValidatorSet {
	return e.epochManager.CurrentValidatorSet()
}

// validatorSetForView returns the validator set that was active at the given view
// — the set that would have signed a QC/TC for it. Use this (not validatorSet)
// for verifying any certificate that may predate the current set, so verification
// stays correct across an epoch-boundary validator-set change.
func (e *ConsensusEngine) validatorSetForView(view ViewNumber) *ValidatorSet {
	return e.epochManager.ValidatorSetForView(uint64(view))
}

// resolveQCValidatorSet returns the validator set to verify a certificate with
// bitmapLen signer slots that was formed at the given view. It first tries the
// view-derived set; if its size matches the bitmap it is used directly. On a size
// mismatch (epoch drift — e.g. a certificate carried across a validator-set change
// whose view no longer maps cleanly), it falls back to the same-sized known set.
// The subsequent BLS aggregate check confirms correctness, so this can only ever
// pick the RIGHT set or fail the signature — never admit a forged certificate.
func (e *ConsensusEngine) resolveQCValidatorSet(view ViewNumber, bitmapLen int) *ValidatorSet {
	if e.p1Set != nil {
		// Profile 1 (AM5, E13): the genesis set, never a same-size fallback.
		return e.p1Set
	}
	primary := e.validatorSetForView(view)
	if primary != nil && int(primary.Len()) == bitmapLen {
		return primary
	}
	if vs := e.epochManager.FindValidatorSetByLen(uint32(bitmapLen)); vs != nil {
		return vs
	}
	return primary
}

// SetTwoPhaseVote switches between classic import-gated Round-1 voting
// (false) and two-phase voting (true): R1 on static validation, R2 gated on
// local import. Call before Start; thread-safe.
func (e *ConsensusEngine) SetTwoPhaseVote(on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.twoPhaseVote = on
}

// CurrentValidatorSet returns the active validator set (thread-safe).
func (e *ConsensusEngine) CurrentValidatorSet() *ValidatorSet {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.validatorSet()
}

// ReconfigManager returns the reconfiguration manager for proposing
// validator set changes. The returned manager is safe for concurrent use
// only when accessed through the engine's lock (via ProcessEvent).
func (e *ConsensusEngine) ReconfigManager() *ReconfigurationManager {
	return e.reconfigMgr
}

func (e *ConsensusEngine) emit(output EngineOutput) error {
	if contentionDiagEnabled {
		output.EmittedAt = time.Now()
	}
	select {
	case e.outputCh <- output:
		return nil
	default:
	}
	// Channel full — log and drop. Never sleep with engine lock held.
	if isCriticalOutput(output.Type) {
		log.Error("CRITICAL: consensus output channel full, dropping", "type", output.Type, "view", e.roundState.CurrentView())
	}
	mxOutputDrops.Inc()
	log.Warn("consensus output dropped (channel full)", "type", output.Type, "view", e.roundState.CurrentView())
	return ErrOutputChannelClosed
}

func isCriticalOutput(t EngineOutputType) bool {
	return t == OutputBlockCommitted || t == OutputBroadcast ||
		t == OutputSendToValidator || t == OutputEquivocationDetected ||
		t == OutputEpochTransition
}

// sendStampsMaxViews bounds ConsensusEngine.sendByView: a view whose
// message is never published (a timed-out view, a dropped output) or
// whose record is never claimed by publishCommittedTiming leaves an entry
// behind. Pruned oldest-first once the map exceeds this, under sendMu.
const sendStampsMaxViews = 64

// recordSendStamp is S17's sender-side timing recorder, called from
// handleBroadcast/handleSendToValidator's background goroutines (Service,
// service.go) after the actual publish completes -- i.e. AFTER the output
// already left the engine via emit(), on a goroutine that never holds
// e.mu. Guarded by sendMu, a leaf lock (see the struct field comment):
// never held while e.mu is held, and e.mu is never acquired while this is
// held, so it cannot contend with or deadlock against the consensus hot
// path. No-op unless the diagnostic is on.
func (e *ConsensusEngine) recordSendStamp(view ViewNumber, msgType ConsensusMsgType, emit, deq, pub0, pub1 time.Time, path string) {
	// No contentionDiagEnabled check here: both call sites (handleBroadcast,
	// handleSendToValidator) already gate on it before ever computing a
	// non-zero emit, so this stays a pure function of its arguments --
	// straightforward to unit test without the env-gated package var.
	if emit.IsZero() {
		return
	}
	stamp := sendMsgStamp{
		emit2Deq: durSince(emit, deq),
		deq2Pub:  durSince(deq, pub0),
		pubDur:   durSince(pub0, pub1),
		pubAtMs:  pub1.UnixMilli(),
		path:     path,
		ok:       true,
	}
	e.sendMu.Lock()
	defer e.sendMu.Unlock()
	if e.sendByView == nil {
		e.sendByView = make(map[ViewNumber]*perViewSendStamps)
	}
	rec, ok := e.sendByView[view]
	if !ok {
		if len(e.sendByView) >= sendStampsMaxViews {
			e.pruneOldestSendStampLocked()
		}
		rec = &perViewSendStamps{}
		e.sendByView[view] = rec
	}
	switch msgType {
	case MsgProposal:
		rec.proposal = stamp
	case MsgVote:
		rec.prepareVote = stamp
	case MsgPrepareQC:
		rec.prepareQC = stamp
	case MsgCommitVote:
		rec.commitVote = stamp
	}
}

// pruneOldestSendStampLocked drops the lowest-numbered view's entry.
// Caller must hold sendMu. Views only increase, so "lowest" is "oldest."
func (e *ConsensusEngine) pruneOldestSendStampLocked() {
	var oldest ViewNumber
	first := true
	for v := range e.sendByView {
		if first || v < oldest {
			oldest, first = v, false
		}
	}
	if !first {
		delete(e.sendByView, oldest)
	}
}

// takeSendStamps claims (pops) a view's sender-side stamps, called once
// from publishCommittedTiming when that view commits. Returns nil if no
// message this node sent for that view has finished publishing yet (a
// slow publish that outlives the view is simply not attributed -- see
// docs/QS_BLOCK_TIME_BUDGET.md 6cl's method note).
func (e *ConsensusEngine) takeSendStamps(view ViewNumber) *perViewSendStamps {
	e.sendMu.Lock()
	defer e.sendMu.Unlock()
	rec := e.sendByView[view]
	delete(e.sendByView, view)
	return rec
}

// durSince is time.Time.Sub with a floor of zero, guarding against a
// non-monotonic pair (clock adjustment) producing a negative duration.
func durSince(earlier, later time.Time) time.Duration {
	d := later.Sub(earlier)
	if d < 0 {
		return 0
	}
	return d
}

func (e *ConsensusEngine) advanceToView(newView ViewNumber) error {
	if newView <= e.roundState.CurrentView() {
		return nil
	}
	// Keep the closing view's R1 and commit votes (if this node led it)
	// before the trackers are reset and before an epoch boundary changes the set.
	e.closeLedView()
	e.closeSideVoteView(newView)

	// S19 (6co): the view this node (possibly as leader) is about to leave is
	// ending, one way or another. If it proposed a block that never reached
	// journalCommitVote (a timeout: PrepareQC never formed, so tryFormPrepareQC
	// never got there), release any write latch waiting on it now rather than
	// making the write path sit out its full configured timeout. On the
	// ordinary success path this block's latch was already fired ("journal")
	// before advanceToView is ever reached here (voting.go's tryFormCommitQC
	// calls advanceToView AFTER emitting OutputBlockCommitted, which itself
	// only runs once CommitQC formed, which requires PrepareQC to have formed
	// first) -- so this is a harmless, idempotent no-op fire in that case
	// (writeLatch.Fire: first writer wins). No-op entirely when the switch is
	// off: selfProposalHash is only ever set when it is on.
	if leaderWriteAfterJournalEnabled && e.selfProposalHash != (types.Hash{}) {
		e.fireWriteLatch(e.selfProposalHash, "abandoned")
		e.selfProposalHash = types.Hash{}
	}

	// Save current PrepareQC for piggybacking.
	e.previousPrepareQC = e.prepareQC
	e.dropCommittedHeadWaitsOnViewChange(newView)

	// Cross every epoch boundary between the current epoch and newView's epoch,
	// not only a newView that lands exactly on a boundary: a SyncInfo/TC jump
	// can skip boundaries, and the epoch counter must keep matching the view.
	// A staged set activates at the first boundary crossed; the others carry
	// the active set forward.
	epochBoundary := false
	if e.epochManager.EpochsEnabled() {
		target := e.epochManager.EpochForView(uint64(newView))
		for e.epochManager.CurrentEpoch() < target {
			epochBoundary = true
			boundary := ViewNumber(e.epochManager.BoundaryViewForEpoch(e.epochManager.CurrentEpoch() + 1))
			stop, err := e.crossEpochBoundary(boundary)
			if err != nil || stop {
				return err
			}
		}
	}

	// Feed completed local views into the pacemaker before resetting its next
	// deadline. Without this observation, its adaptive timeout never receives
	// a sample and every successful heavy block resets back to the short
	// configured base, causing repeated rebuilds when load rises abruptly.
	// Catch-up/missing or non-monotonic timestamps are not latency samples.
	if e.viewTiming.View == e.roundState.CurrentView() &&
		!e.viewTiming.ViewStart.IsZero() && e.viewTiming.CommitQCFormed != nil {
		if latency := e.viewTiming.CommitQCFormed.Sub(e.viewTiming.ViewStart); latency > 0 {
			e.pacemaker.ObserveCommitLatency(latency)
		}
	}
	e.logVoteIntake()
	e.roundState.AdvanceView(newView)
	e.viewHint.Store(e.roundState.CurrentView())
	e.named.poke()
	if e.viewCertObs != nil {
		e.viewCertObs.viewEntered(e.roundState.CurrentView())
	}
	// V14-3: failed aggregate checks at or below the lock are dead weight.
	e.certCache.dropFailedAtOrBelow(e.roundState.LockedQC().View)
	e.resetPacemakerOnEntry(newView)
	e.voteCollector = nil
	e.commitCollector = nil
	e.timeoutCollector = nil
	e.prepareQC = nil
	e.dropHeldCommitQC("held-prepareqc-view-change") // a held two-phase CommitVote is view-scoped
	// Keep importedBlocks/importedFIFO across the view change: a block we have
	// imported we still have, and the next leader typically RE-proposes the same
	// (uncommitted) block in the new view. Wiping it made the re-proposed block
	// look un-imported, so processProposal deferred the vote — but the block was
	// already imported and never re-emits an import event, so the vote was never
	// cast and the round could only ever time out (import-gated-vote deadlock).
	// Drop only pending proposals for views we have already left (they are stale;
	// a vote for a past view is rejected by the leader anyway).
	for v := range e.pendingProposals {
		if v < newView {
			delete(e.pendingProposals, v)
		}
	}
	for v := range e.pendingJustifyBlocks {
		if v < newView {
			delete(e.pendingJustifyBlocks, v)
		}
	}
	for v := range e.pendingJustifyViews {
		if v < newView {
			delete(e.pendingJustifyViews, v)
		}
	}
	for v := range e.pendingJustifyAlts {
		if v < newView {
			delete(e.pendingJustifyAlts, v)
		}
	}
	e.equivocationTracker = make(map[ValidatorIndex]types.Hash)
	e.commitEquivocationTracker = make(map[ValidatorIndex]types.Hash)
	e.equivocationSigs = make(map[ValidatorIndex][]byte)
	e.commitEquivocationSigs = make(map[ValidatorIndex][]byte)
	e.prepareVoteBuf = e.prepareVoteBuf[:0]
	e.commitVoteBuf = e.commitVoteBuf[:0]
	// Retain verified observations above the new view. Timeout payloads are
	// deterministic and GossipSub suppresses repeat publications, so clearing
	// them here can strand a node after the first weak jump. Validator indexes
	// can change at an epoch boundary, however, so observations verified under
	// the old set must not survive that transition.
	// Observations for exactly the entered view are verified Timeout(newView)
	// messages: they seed the new view's collector after the replay below
	// (AM33(b): they count toward f+1 however this view was entered).
	var enteredViewTimeouts []*TimeoutMessage
	if epochBoundary {
		e.futureTimeouts = make(map[ValidatorIndex]*TimeoutMessage)
	} else {
		for sender, observed := range e.futureTimeouts {
			if observed.View == newView && e.profile1() {
				enteredViewTimeouts = append(enteredViewTimeouts, observed)
			}
			if observed.View <= newView {
				delete(e.futureTimeouts, sender)
			}
		}
	}

	// Preserve timing from committed view, publish it to observers, and export
	// the per-stage breakdown (metrics + one compact log line). Timed-out views
	// never reach a CommitQC and are therefore not sampled.
	if e.viewTiming.CommitQCFormed != nil {
		e.publishCommittedTiming(e.viewTiming)
	}
	e.viewTiming = newViewTiming(newView)

	// AM38 item 9: the entered view is durable before this node acts in it
	// (replayed votes below, the leader's proposal and timer on the
	// OutputViewChanged the caller emits next).
	e.journalViewEntry(newView)

	// Replay buffered messages for the new view.
	// The kept entries are filtered in place (a subset, so every bound
	// still holds); only admitFutureMsg appends.
	var toReplay []futureMsg
	kept := e.futureMsgBuffer[:0]
	for _, fm := range e.futureMsgBuffer {
		if fm.view == newView {
			toReplay = append(toReplay, fm)
		} else if fm.view > newView && fm.view <= newView+FutureViewWindow {
			kept = append(kept, fm)
		}
	}
	for i := len(kept); i < len(e.futureMsgBuffer); i++ {
		e.futureMsgBuffer[i] = futureMsg{}
	}
	e.futureMsgBuffer = kept
	e.nameHeldProposals()

	for _, fm := range toReplay {
		// time.Time{}: a replayed future-buffered message's original network
		// arrival time is not retained in futureMsg, so its contention stamps
		// (S14) are correctly left unmeasured rather than misattributed. Its
		// sending peer is retained and passed on.
		if err := e.dispatchMessage(fm.msg, msgTiming{from: fm.from}); err != nil {
			log.Debug("buffered message replay failed", "view", newView, "err", err)
		}
	}

	for _, observed := range enteredViewTimeouts {
		if e.roundState.CurrentView() != newView {
			break // the seeds or the replay already moved the view on
		}
		if err := e.processTimeout(observed); err != nil {
			log.Debug("hotstuff: entered-view timeout seed not counted",
				"view", newView, "sender", observed.Sender, "err", err)
		}
	}

	return nil
}

// crossEpochBoundary moves the epoch manager across the boundary whose first
// view is boundary. The next-epoch validator set, if any, was already staged
// at CommitQC time; here it is only activated. stop reports that this node was
// removed from the set and must stop participating.
func (e *ConsensusEngine) crossEpochBoundary(boundary ViewNumber) (stop bool, err error) {
	// The next-epoch validator set was already staged at CommitQC time
	// (ReconfigurationManager.MarkCommitted -> EpochManager.StageNextEpoch), which
	// is precisely what makes it visible to QC verification BEFORE this boundary —
	// a catching-up node verifies post-boundary blocks against the staged set via
	// resolveQCValidatorSet/FindValidatorSetByLen. Here we only ACTIVATE it.
	if e.epochManager.HasStagedNext() {
		if err := e.emit(EngineOutput{
			Type:           OutputEpochStaged,
			NewEpoch:       e.epochManager.CurrentEpoch() + 1,
			ValidatorCount: e.epochManager.PeekNextSet().Len(),
		}); err != nil {
			return false, err
		}
	}

	if e.epochManager.AdvanceEpoch(uint64(boundary)) {
		// The set changed. Re-derive our own index in the now-active set. This also
		// covers a node that joined/rejoined via block sync: without it the node
		// keeps its stale observer index and fails BLS verification on every signed
		// message it emits. myIndex may be NonMemberIndex here (an observer being
		// added), so match on the stored self address, not a set index.
		myAddr := e.myAddr
		newIdx := e.validatorSet().FindByAddress(myAddr)
		switch {
		case newIdx >= 0:
			wasInactive := !e.isMember()
			e.myIndex = ValidatorIndex(newIdx)
			if wasInactive {
				// Just added (fresh bootstrap or rejoin after removal): resume
				// participation. removed is cleared and the pacemaker is reset for
				// the current view by the ResetForView at the end of advanceToView.
				e.removed = false
				log.Info("This node added to validator set at epoch boundary",
					"address", myAddr.Hex(), "index", newIdx, "epoch", e.epochManager.CurrentEpoch())
			}
		case e.isMember():
			// Was an active member, now removed from the set.
			log.Warn("This node removed from validator set at epoch boundary",
				"address", myAddr.Hex(), "epoch", e.epochManager.CurrentEpoch())
			_ = e.emit(EngineOutput{Type: OutputEpochTransition, Removed: true})
			e.removed = true
			e.myIndex = NonMemberIndex // stay silent but keep processing to detect re-add
			e.pacemaker.Stop()
			return true, nil // stop consensus participation immediately
			// default (already inactive and still not in the set): stay an observer.
		}

		newEpoch := e.epochManager.CurrentEpoch()
		validatorCount := e.validatorSet().Len()
		log.Info("epoch transition at view boundary",
			"epoch", newEpoch,
			"validators", validatorCount,
			"quorum", e.validatorSet().QuorumSize(),
			"view", boundary,
		)
		// OPEN ISSUE (AM48 review of 652111b3, pre-existing, not fixed
		// here): AdvanceEpoch above has already moved the epoch and the set
		// (and myIndex was re-resolved), so if this emit fails the error
		// returns with the epoch and myIndex moved on while the view stays
		// at the caller's from (advanceToView returns before AdvanceView).
		// A later advanceToView finds the epoch already current and does
		// not cross (or emit) this boundary again; nothing rolls the epoch
		// back.
		if err := e.emit(EngineOutput{
			Type:           OutputEpochTransition,
			NewEpoch:       newEpoch,
			ValidatorCount: validatorCount,
		}); err != nil {
			return false, err
		}
	}
	return false, nil
}

// Message processing

func (e *ConsensusEngine) processMessage(msg ConsensusMsg, mt msgTiming) error {
	if err := e.voids.Load().message(&msg); err != nil {
		return err // refused at the door already, this is for the roads inside
	}
	e.noteOwnMessageLocked(&msg)
	e.offerOlderCommits(&msg)
	// AM36 item 5 (every mode): a malformed proposal is refused before the
	// future buffer, the QC view jump and the stale QC adoption below.
	if msg.Type == MsgProposal {
		if p, ok := msg.Payload.(*Proposal); ok {
			if err := e.refuseMalformedProposal(p); err != nil {
				return err
			}
		}
	}
	// SyncInfo: adopt any piggybacked TC before view gating, so a lagging node
	// catches up from a vote/timeout even if it missed the NewView.
	if err := e.processEmbeddedTC(&msg); err != nil {
		return err
	}

	msgView := messageView(msg)
	currentView := e.roundState.CurrentView()

	// Buffer future messages within window. Decide and NewView are exempt.
	if msgView > 0 {
		isExempt := msg.Type == MsgDecide || msg.Type == MsgNewView ||
			(msg.Type == MsgTimeout && msgView <= currentView+FutureViewWindow)

		if msgView > currentView && !isExempt {
			if msgView <= currentView+FutureViewWindow {
				e.bufferFutureMsg(msgView, msg, mt.from)
				return nil
			}

			// Beyond window: attempt QC-based view jump.
			if jumped, err := e.tryQCViewJump(&msg, msgView); err != nil {
				return err
			} else if jumped {
				newCurrent := e.roundState.CurrentView()
				if msgView == newCurrent {
					return e.dispatchMessage(msg, mt)
				} else if msgView > newCurrent && msgView <= newCurrent+FutureViewWindow {
					e.bufferFutureMsg(msgView, msg, mt.from) // admitFutureMsg enforces the bounds
				}
			}
			return nil
		}
	}

	// Discard stale messages (except Decide/NewView). A stale proposal is
	// still checked against the view's recorded first proposal so a double
	// proposal arriving after the view advanced is caught as equivocation.
	if msgView > 0 && msgView < currentView && msg.Type != MsgDecide && msg.Type != MsgNewView {
		// v1.3.1 G2: a late PrepareQC or proposal still carries verifiable
		// certificates; those above the lock raise it.
		adoptErr := e.adoptLateMessageQC(&msg)
		var forged *InvalidSignatureError
		if msg.Type == MsgProposal && !errors.As(adoptErr, &forged) {
			if p, ok := msg.Payload.(*Proposal); ok {
				e.checkStaleProposal(p)
			}
		}
		if msg.Type == MsgCommitVote {
			if cv, ok := msg.Payload.(*CommitVote); ok && cv != nil {
				e.checkLateCommitVote(cv, mt.from)
				if err := e.countLateCommitVote(cv); err != nil && adoptErr == nil {
					adoptErr = err
				}
			}
		}
		if msg.Type == MsgVote {
			if v, ok := msg.Payload.(*Vote); ok && v != nil {
				e.checkLateVote(v, mt.from)
			}
		}
		if msg.Type == MsgTimeout {
			if tm, ok := msg.Payload.(*TimeoutMessage); ok && tm != nil && certViewValid(tm.View) {
				if err := e.adoptLateTimeoutHighQC(tm); err != nil && adoptErr == nil {
					adoptErr = err
				}
				if err := e.answerLateTimeout(tm); err != nil && adoptErr == nil {
					adoptErr = err
				}
			}
		}
		return adoptErr
	}

	return e.dispatchMessage(msg, mt)
}

// dispatchMessage routes a decoded consensus message to its handler. mt is
// S14/S17's diagnostic arrival timing (zero unless N42_CONTENTION_DIAG=1,
// or for a replayed future-buffered message whose original timing is not
// retained -- see advanceToView).
func (e *ConsensusEngine) dispatchMessage(msg ConsensusMsg, mt msgTiming) error {
	if msg.Payload == nil {
		return ErrInvalidMessage
	}
	switch msg.Type {
	case MsgProposal:
		p, ok := msg.Payload.(*Proposal)
		if !ok || p == nil {
			return ErrInvalidMessage
		}
		return e.processProposal(p, mt)
	case MsgVote:
		v, ok := msg.Payload.(*Vote)
		if !ok || v == nil {
			return ErrInvalidMessage
		}
		return e.processVote(v, mt)
	case MsgCommitVote:
		cv, ok := msg.Payload.(*CommitVote)
		if !ok || cv == nil {
			return ErrInvalidMessage
		}
		return e.processCommitVote(cv, mt)
	case MsgPrepareQC:
		pqc, ok := msg.Payload.(*PrepareQCMsg)
		if !ok || pqc == nil {
			return ErrInvalidMessage
		}
		return e.processPrepareQC(pqc, mt)
	case MsgTimeout:
		tm, ok := msg.Payload.(*TimeoutMessage)
		if !ok || tm == nil {
			return ErrInvalidMessage
		}
		return e.processTimeout(tm)
	case MsgNewView:
		nv, ok := msg.Payload.(*NewViewMsg)
		if !ok || nv == nil {
			return ErrInvalidMessage
		}
		return e.processNewView(nv)
	case MsgDecide:
		d, ok := msg.Payload.(*Decide)
		if !ok || d == nil {
			return ErrInvalidMessage
		}
		return e.processDecide(d)
	}
	return ErrInvalidMessage
}

func messageView(msg ConsensusMsg) ViewNumber {
	if msg.Payload == nil {
		return 0
	}
	switch msg.Type {
	case MsgProposal:
		if p, ok := msg.Payload.(*Proposal); ok && p != nil {
			return p.View
		}
	case MsgVote:
		if v, ok := msg.Payload.(*Vote); ok && v != nil {
			return v.View
		}
	case MsgCommitVote:
		if cv, ok := msg.Payload.(*CommitVote); ok && cv != nil {
			return cv.View
		}
	case MsgPrepareQC:
		if pqc, ok := msg.Payload.(*PrepareQCMsg); ok && pqc != nil {
			return pqc.View
		}
	case MsgTimeout:
		if tm, ok := msg.Payload.(*TimeoutMessage); ok && tm != nil {
			return tm.View
		}
	case MsgNewView:
		if nv, ok := msg.Payload.(*NewViewMsg); ok && nv != nil {
			return nv.View
		}
	case MsgDecide:
		if d, ok := msg.Payload.(*Decide); ok && d != nil {
			return d.View
		}
	}
	return 0
}

func extractQCFromMessage(msg *ConsensusMsg) *QuorumCertificate {
	if msg == nil || msg.Payload == nil {
		return nil
	}
	switch msg.Type {
	case MsgProposal:
		if p, ok := msg.Payload.(*Proposal); ok && p != nil {
			qc := p.JustifyQC
			return &qc
		}
	case MsgTimeout:
		if tm, ok := msg.Payload.(*TimeoutMessage); ok && tm != nil {
			qc := tm.HighQC
			return &qc
		}
	case MsgDecide:
		if d, ok := msg.Payload.(*Decide); ok && d != nil {
			qc := d.CommitQC
			return &qc
		}
	case MsgPrepareQC:
		if pqc, ok := msg.Payload.(*PrepareQCMsg); ok && pqc != nil {
			qc := pqc.QC
			return &qc
		}
	case MsgNewView:
		if nv, ok := msg.Payload.(*NewViewMsg); ok && nv != nil {
			qc := nv.TimeoutCert.HighQC
			return &qc
		}
	}
	return nil
}

// extractHighTCFromMessage returns the piggybacked (SyncInfo) TC carried on a
// vote/commit-vote/timeout message, or nil if none. NewView carries its TC on
// its own dedicated path (processNewView) and is intentionally excluded here.
func extractHighTCFromMessage(msg *ConsensusMsg) *TimeoutCertificate {
	if msg == nil || msg.Payload == nil {
		return nil
	}
	switch msg.Type {
	case MsgVote:
		if v, ok := msg.Payload.(*Vote); ok && v != nil {
			return v.HighTC
		}
	case MsgCommitVote:
		if cv, ok := msg.Payload.(*CommitVote); ok && cv != nil {
			return cv.HighTC
		}
	case MsgTimeout:
		if tm, ok := msg.Payload.(*TimeoutMessage); ok && tm != nil {
			return tm.HighTC
		}
	}
	return nil
}

// processEmbeddedTC implements the SyncInfo view-sync rule (Jolteon/Aptos): a
// TC piggybacked on any vote/timeout is the network's proof that view tc.View
// completed, so a lagging validator adopts it immediately — advancing to
// the view after tc.View (tc.View+1, or the next tenure window under
// rotate-on-timeout) and locking on tc.HighQC — without waiting for a NewView it may
// have missed. Runs before the view-gated buffering in processMessage so the
// jump happens even for far-future messages. Safety is unaffected: advancing
// views never violates the voting rule.
//
// Nothing is taken from a rejected carrier: the TC is used only once the
// carrier itself passes its own checks (verifySender: view bound,
// member sender, signature). Both checks run only for a TC that would be
// acted on (it advances the view or is above the held TC), so the common
// case, a carrier repeating the TC already held, costs no pairing.
func (e *ConsensusEngine) processEmbeddedTC(msg *ConsensusMsg) error {
	tc := extractHighTCFromMessage(msg)
	if tc == nil || tc.View == 0 || !certViewValid(tc.View) {
		return nil
	}

	currentView := e.roundState.CurrentView()
	targetView := e.viewAfterTC(tc.View)
	if targetView <= currentView {
		if held := e.roundState.HighestTC(); held != nil && tc.View <= held.View &&
			e.certAddsNothing(&tc.HighQC) {
			return nil // not higher, and its HighQC adds nothing
		}
	}
	// The carrier's signature first, then the TC and its high QC: a
	// certificate is looked at only when a member brings it.
	if err := e.verifySender(msg); err != nil {
		log.Debug("ignoring piggybacked TC: carrier rejected", "tcView", tc.View, "err", err)
		return nil
	}
	if err := e.verifySyncInfoTC(tc); err != nil {
		log.Debug("ignoring piggybacked TC", "tcView", tc.View, "err", err)
		return nil
	}

	// A stale TC moves no view by itself (AM48 1.3). It is still recorded
	// (if higher than what we hold) so we keep re-propagating the freshest
	// TC; it verified above: the highest TC is re-sent as HighTC and
	// journalled as EntryTC, and an unverified certificate is neither. Its
	// HighQC is a 1.2 source (adoptQC): in place at or below the view,
	// qc.view + 1 above it.
	if targetView <= currentView {
		return e.syncInfoTCJump(tc)
	}

	log.Info("SyncInfo TC view jump: catching up to network",
		"currentView", currentView, "targetView", targetView, "tcView", tc.View, "highQCView", tc.HighQC.View)
	return e.syncInfoTCJump(tc)
}

// errNoSender: a PrepareQC and a Decide message name no sender and are not
// signed; their certificate is all there is to check.
var errNoSender = errors.New("message names no sender")

// verifySender runs a message's own checks before any certificate it carries
// is looked at: its view is within the bound (non-zero, not 2^64-1), its
// sender is a member of the set for that view (the genesis set on profile 1)
// and its signature verifies over the message's signing bytes in this chain's
// domain. Whether a proposer or a NewView's sender leads the view is not
// checked here. Caller must hold e.mu.
func (e *ConsensusEngine) verifySender(msg *ConsensusMsg) error {
	from, err := e.senderOf(msg)
	if err != nil {
		return err
	}
	return e.verifySenderIn(from, e.carrierKeySets(from.view))
}

// carrierKeySets lists the validator sets a carrier's sender key is looked
// up in, as resolveQCValidatorSet resolves a TC's set: on profile 1 the
// genesis set only; elsewhere the set for the carrier's view first, then
// the staged next, current, previous and historical sets, so a node lagging
// across an epoch boundary still accepts a carrier signed by the new set.
// The BLS check decides; a wrong set only fails it. Caller must hold e.mu.
func (e *ConsensusEngine) carrierKeySets(view ViewNumber) []*ValidatorSet {
	if e.p1Set != nil {
		return []*ValidatorSet{e.p1Set}
	}
	em := e.epochManager
	var out []*ValidatorSet
	add := func(vs *ValidatorSet) {
		if vs == nil {
			return
		}
		for _, have := range out {
			if have == vs {
				return
			}
		}
		out = append(out, vs)
	}
	add(e.validatorSetForView(view))
	add(em.nextSet)
	add(em.currentSet)
	add(em.prevSet)
	for _, vs := range em.historicalSets {
		add(vs)
	}
	return out
}

// verifySyncInfoTC verifies a TC that arrived without a signed carrier
// (SyncInfo, view_cert): the TC aggregate against the set that signed it,
// then its embedded high_qc in either domain. Caller must hold e.mu.
func (e *ConsensusEngine) verifySyncInfoTC(tc *TimeoutCertificate) error {
	if err := e.verifyTCWithSet(tc, e.resolveQCValidatorSet(tc.View, len(tc.Signers))); err != nil {
		return fmt.Errorf("invalid TC signature: %w", err)
	}
	if err := e.verifyEmbeddedQC(&tc.HighQC); err != nil {
		return fmt.Errorf("invalid TC high_qc: %w", err)
	}
	return nil
}

// syncInfoTCJump adopts a TC verified by verifySyncInfoTC through adoptQC
// (AM48 1.3): the TC becomes the highest TC, its high_qc is adopted and the
// view entered when viewAfterTC(tc.View) is above the current view. AM33: a
// TC entry keeps the consecutive-timeout count. Caller must hold e.mu.
func (e *ConsensusEngine) syncInfoTCJump(tc *TimeoutCertificate) error {
	_, err := e.adoptQC(&tc.HighQC, adoptSrc{name: "sync-tc", tc: tc})
	return err
}

func (e *ConsensusEngine) tryQCViewJump(msg *ConsensusMsg, msgView ViewNumber) (bool, error) {
	qc := extractQCFromMessage(msg)
	if qc == nil || qc.View == 0 {
		return false, nil
	}
	if err := e.verifySender(msg); err != nil && !errors.Is(err, errNoSender) {
		return false, err
	}
	if e.verifyJumpQC(qc, msg.Type) != nil {
		return false, nil
	}
	return e.qcViewJump(qc, adoptSrc{name: "qc-view-jump", carrierView: msgView})
}

// verifyJumpQC verifies a QC in the domain its carrier implies: a Decide
// carries a CommitQC (commit domain), a PrepareQC message a PrepareQC (vote
// domain). A proposal's JustifyQC, a timeout's and a NewView's high QC are
// the sender's lock, which may be a CommitQC adopted from a Decide: those
// verify in either domain, as every embedded QC does (verifyEmbeddedQC).
// v1.3.1 G2(e): checking them only in the vote domain dropped a valid
// commit-domain QC and the jump with it. Caller must hold e.mu.
func (e *ConsensusEngine) verifyJumpQC(qc *QuorumCertificate, carrier ConsensusMsgType) error {
	vs := e.resolveQCValidatorSet(qc.View, len(qc.Signers))
	switch carrier {
	case MsgDecide:
		return e.verifyCommitQCWithSet(qc, vs)
	case MsgPrepareQC:
		return e.verifyQCWithSet(qc, vs)
	default:
		return e.verifyQCAnyDomainWithSet(qc, vs)
	}
}

// qcViewJump moves to qc.View + 1 on a QC its caller verified (as
// tryQCViewJump does) through adoptQC: lock on it, request sync, advance; a
// QC that does not move the view only raises the lock. It reports whether
// the view moved.
//
// A QC only proves the network reached qc.View, so the highest view it can
// justify advancing to is qc.View+1. Do NOT bump to msgView: this path runs
// before the message's own signature/proposer is verified (dispatchMessage
// → processProposal happens later), and msgView is fully
// attacker-controlled. Trusting it would let a single node wrap a real,
// public QC in a message carrying an arbitrarily high view and push any
// peer's view permanently to that height (a liveness DoS, and persisted
// across restarts) — the same unbounded view-jump the H2 fix closed on the
// timeout path. Higher jumps must be proven by a TC via processEmbeddedTC,
// never by a bare view number. Caller must hold e.mu.
func (e *ConsensusEngine) qcViewJump(qc *QuorumCertificate, src adoptSrc) (bool, error) {
	// The carrier's own signature is not checked here: a QC of the current
	// view is raised in place (n42-52's ruling), a higher one enters q+1.
	src.qcEntry, src.syncRequired = true, true
	return e.adoptQC(qc, src)
}

// verifyEmbeddedQC verifies a QC embedded in a timeout or NewView message.
// The genesis QC (view 0) is exempt; profile 1 takes only its exact form.
func (e *ConsensusEngine) verifyEmbeddedQC(qc *QuorumCertificate) error {
	if qc.View == 0 {
		if e.profile1() && !isCanonicalGenesisQC(qc) {
			return errors.New("view-0 QC is not the genesis QC")
		}
		return nil
	}
	return e.verifyQCAnyDomainWithSet(qc, e.resolveQCValidatorSet(qc.View, len(qc.Signers)))
}

# Committed-head vote rule (design note, 2026-12-14)

Status: implemented for main on branch `feat/committed-head-vote-rule`
(`internal/consensus/hotstuff/committed_head_rule.go`); see "gov5
implementation" at the end. Not for the pin (R5 covers the pin).
Originally design only. Port of the perf-branch rule (gov5 commits 031dd49fb
and 6c6d0affb: `internal/consensus/hotstuff/committed_floor.go`,
`vote_defer_retry.go`; the safety halt in `safety_halt.go` is already on
main). Written client-neutral so gov5, rs and 26 implement the same rule.

## Problem

The HotStuff-2 vote rule compares views only: a proposal is voted when
`justify.view >= lock.view` and the block extends its justify block. Both
inputs come from the consensus record. When that record is gone or lower
than what the node actually did, nothing stops the node from voting for a
block that conflicts with a block it has already committed:

- R2 (lock guard review, 2026-12-14): the record is lost, the member is
  rebuilt by sync and started with an operator vote floor. Its lock is
  genesis, and above the floor it votes for a sibling of its committed
  block. The AM43 floor only refuses views at or below the floor.
- Round S131 (2026-10-24): every consensus record was reset; three nodes
  that had committed block f343 voted for its sibling at the same height,
  and the fleet split.

The chain layer refuses to COMMIT a conflicting block (commit-conflict
check, safety halt), but by then the conflicting QC may already exist. The
rule below stops the node from helping to form it.

## Rule

**Every vote must extend the committed head. A vote whose ancestry to the
committed head is unresolved abstains; it never passes by default.**

- Committed head (C): the highest block this node's chain has committed,
  as the chain database records it. This is the QC-backed committed-head
  marker that only the commit-to-canonical step writes (gov5:
  `HotStuffCommittedHead`), not the consensus record and not the in-memory
  lock. It survives the loss or reset of the consensus record because it
  lives with the chain data, and a node rebuilt by sync has it from sync.
- Applies to every signature that endorses a block: the Round-1 (prepare)
  vote, the Round-2 (commit) vote, a leader's proposal (the proposal is
  the leader's Round-1 commitment), and every held, deferred or re-sent
  form of these. It does not apply to Timeouts, which endorse no block.
- Verdict for block B against C (height h_C):
  - **allow**: B == C; or B is at or below h_C and is the canonical
    (committed) block at its height; or B is above h_C and its ancestor at
    height h_C is C.
  - **refuse**: B is at or below h_C and is not the committed block at its
    height; or the walk from B down to height h_C reaches a block other
    than C.
  - **wait** (unresolved ancestry): some link from B down to height h_C is
    not known locally; or the walk exceeds a bound (gov5: 4 x the imported
    block window); or the committed-head marker cannot be read.
- A refuse drops the vote for good (logged, counted). A wait holds it and
  re-checks on every event that can add a link or move C: a header becomes
  known, a block is checked or imported, the committed head advances. Gov5
  also uses a bounded timer (20 ms steps, about 6 s). The held vote is
  released only by running the vote path again, so every other check of an
  immediate vote applies; a view change drops it.
- No committed head beyond genesis: allow (a fresh chain has nothing to
  conflict with).
- Local commit: a Decide or CommitQC whose block refuses is not committed
  locally (the view still follows), and the existing safety halt handles a
  verified conflicting CommitQC.

## What "unresolved ancestry" means after a sync or a floor start

- After a sync the chain database holds the committed chain up to C, with
  headers. Blocks above C are proposals not yet seen: their parent links
  arrive with the proposal and the block-known events. A proposal whose
  parent is C, or whose parent is a block the node has seen extend C,
  resolves at once. One whose parent the node has never seen (it is behind
  by more than the window, or the parent's header has not arrived yet)
  waits until the header or block arrives.
- After a floor start with no record, the lock is genesis but C is the
  synced committed head, so the rule protects from the first vote. Until
  the first new commit, every proposal must extend C. A proposal for a
  sibling of C refuses even though the view-only lock rule would pass it.
- The window matters: a node lagging behind by more than its parent window
  waits instead of voting; it does not fail open. Gov5's
  `N42_FLOOR_LAG_HEADERS` keeps hash-bound parent links in a 1024-block
  window for this case.

## Liveness

Honest members still reach 2f+1:

- An honest leader proposes on the highest certified block. Any committed
  block is an ancestor of every later certified block (HotStuff-2 safety
  among honest quorums), so every honest member's C is an ancestor of the
  proposal, and their verdict is allow once they have the links.
- The links arrive with the normal flow: the proposal names its parent,
  the parent's header is known from the previous view, and the commit of C
  happened through blocks every member imported or saw. A member that is
  briefly missing a link waits, and the re-check on header-known, checked,
  imported and committed-head events releases it within the view. The
  6c6d0affb fix exists because the first version dropped waits instead of
  holding them, and a lagging trio then let a view time out.
- A wait is never worse than an abstention: if more than f members wait
  for the whole view, the view times out and the next leader re-proposes.
  Timeouts are not gated, so view change still works.
- Members whose C is behind the others' (they missed a commit) still
  allow: the proposal extends their C too, because it extends the newer
  committed block, which extends theirs.

## Interaction with the AM43 vote floor and runbook R5

- The AM43 floor and this rule are independent and both apply: the floor
  refuses any signature at or below the floor view (equivocation
  protection for a key whose journal is lost); this rule refuses any block
  that conflicts with the committed chain (protection for a lock that is
  lost or lowered). The floor says nothing about which block; this rule
  says nothing about views.
- Proposed runbook rule R5 (rebuilt validator): start only after the old
  instance is stopped; floor = highest view seen on the network + 20;
  before the floor ends, the operator confirms in the log that the member
  processed a commit above that reading; one rebuilt member at a time.
  - With this rule, R5's commit check stops being a safety step and
    becomes a liveness check. Even if the floor ends before the member saw
    a new commit, its votes cannot conflict with its synced committed head.
  - What R5 still covers that this rule does not: a sibling of a block the
    member never committed locally but had commit-voted before the loss
    (its synced C is below that block). Only the lock protects that block,
    and the lock is gone. The floor (signatures above the old instance's
    views) plus seeing a commit above the reading (which raises the lock
    past it) is what covers that window. Keep R5.
  - Leader at a view above the floor before any commit: with this rule its
    proposal must also extend C. Peers may still reject it (its justify is
    old), which is the R2 runbook case (wait for the next commit by
    another leader). It costs liveness only.

## Not in scope

- The rule needs the committed head from the chain database, so a client
  that keeps consensus and chain data in different stores must read the
  chain's marker, not the consensus record.
- Restoring a lowered lock from the committed QC at restart is a separate,
  smaller fix (gov5 `planRestartLocked`, lock raised to a verified C). It
  covers a lock below the record's own C, not a lost record.

Done when: every vote site in each client (prepare, commit, proposal, held,
deferred and re-sent votes) checks the verdict, refuse and wait are kept
apart with wait held and re-checked, the R2 shape of the lock guard review
(record lost, operator floor, sibling of the committed block) gets no vote,
and an honest fleet with one member lagging by more than one block still
commits every view.

## gov5 implementation (feat/committed-head-vote-rule, 2026-12-16)

Coordinator conditions of 2026-12-14 (conditions 1-8) and how gov5 meets
them.

**Where the verdict runs.** `extendsJustify` (every Round-1 path: proposal
already imported, header vote, deferred vote, import notice, standing-vote
catch-up), `processPrepareQC` (Round-2 commit vote, also the re-entry of
every held commit vote), the leader's proposal before its Round-1 journal
entry, and the leader's own commit vote (`tryFormPrepareQC`,
`castLeaderSelfCommitVote`). Timeouts are not gated. With no reader wired
the rule is off (unit tests); `internal/node` wires
`NewDBCommittedChain(chaindata)` for every HotStuff service.

**Condition 1, the marker and its writers.** C is read from
`HotStuffCommittedHead` only (`DBCommittedChain`). Writers on main:

| Writer | Backed by |
|---|---|
| `CommitToCanonicalWith` (`internal/blockchain.go`, the commit step) | its callers: the engine's `OutputBlockCommitted` (a CommitQC this engine formed or a verified Decide), the pending-commit retry of such a block, `maybeCommitFromHeaderQC` (`VerifyCommitQCWithResolvedSet`, commit domain only), the Decide follower (`VerifyH2V4Decide`) and its tip poll (`VerifyH2V4CommitQC`) |
| `snapshotjoin` import (`import.go`, pivot) | the bundle's verified anchor (CP1) |
| `alignCanonicalToAppliedOnStartup` (`blockchain.go`) | no longer a writer (review of the port, 2026-12-16): it pulls canonical back to the applied head and leaves the marker at its last QC-backed value (`TestAlignCanonicalKeepsMarkerBelowApplied`) |
| `qs-replay` `withPinnedFloor` / its restore (`cmd/n42/qsreplay_floor.go`) | none: pins the marker at the replay base (condition 8) |

C never rests on a Round-1 QC: the marker writers above take commit-domain
QCs or the verified anchor only, and the restart's C (condition 7) is
verified in the commit signing domain only
(`verifyRestoreCommittedQCLocked`, `TestRestartPrepareDomainQCIsNotCommitted`).

A synced or imported block never writes the marker: import on a HotStuff
chain is canonical-by-commit-only (`canonicalByCommitOnly`, it returns
before `writeHeadBlock`), and range catch-up canonicalizes through the
header-QC path above, which verifies a commit-domain QC first.

**Condition 2.** A wait arms a 20 ms re-check (`chRetryInterval`) on top of
the event re-checks (header known, checked, imported, committed head
advanced). After `chRetryMaxAttempts` (300, about 6 s) the waiting votes are
dropped and the node abstains in that view (`abstainView`); nothing turns a
wait into an allow by time (`TestCommittedHeadWaitBudget`).

**Condition 3.** A missing marker allows only when the chain database is at
genesis: no canonical block at height 1 and the head block is genesis or
unset. Both move only with a commit on a HotStuff chain, so a fresh chain
votes for its first blocks, while a chain that committed anything (a
snapshot-joined one included) and lost its marker waits. An unreadable
marker, or one naming a block whose header is missing, waits.

**Condition 4.** `hotstuff_vote_committed_head_refused_total` and
`hotstuff_vote_committed_head_wait_total`, each logged once per view, block
and site with `view`, `blockHash`, `committedNumber` (h_C) and
`committedHash`. Also `..._held_total`, `..._released_total`,
`..._wait_expired_total`.

**Condition 5, tests** (`committed_head_rule_test.go`,
`committed_head_fleet_test.go`): R2 shape and S131 shape get no vote in all
three modes (and one vote without the rule); the same-view residual of the
C+E follow-up and the unexact-C sibling vote (C+E ruling (a)) get no vote;
a 7-member fleet with one member that missed four blocks' notices: the
member waits and signs nothing, the six others commit every view it does
not lead (its own views time out: its proposal waits as well); a fleet with
the rule on four of seven members signs and commits exactly as one without
it; a leader whose committed head conflicts with its block does not
propose; the verdict table, the wait budget, and a held commit vote
released when the committed head advances.

**Condition 6, upgrade and seeding.** gov5 writes the marker since
e251f0384 (2026-07-10), on the pin 3fc75ccb and on main, at every commit and
at a snapshot join. A chain-94 member upgraded in place therefore holds a
marker written by its own commits (QC-backed): no seeding step is needed,
and a fleet-wide restart onto the new binary keeps voting. A datadir that
has committed blocks but no marker (an older binary, a store built by
replay or a seed tool that wrote canonical rows without the marker) waits
on every vote unless its restart record holds a CommitQC the restart
verifies (condition 7): that CommitQC is C. Replay output is such a store:
the replay engine writes canonical rows, the head and the continuation
record (lock = committed = the head's CommitQC, `internal/replay/
profile1.go` ContinuationState) but no marker, so on Profile 1 (exact set)
once it has a vote floor (the record is marked as abstaining until then)
it votes from the record's CommitQC until its first commit writes the
marker (`TestCommittedHeadMissingMarkerUsesRestartC`). Without either, if
every member is such a datadir the chain stops; such a store must be
rebuilt from a snapshot bundle (the pivot writes the marker), or the chain
started from genesis. The marker is never seeded from a PrepareQC.

**Condition 7.** C is the higher verified of the marker and the restart
record's CommitQC. The restart records the committed QC it verified against
its exact set in the commit domain (`restartPlan.committedVerified`,
`noteRestartCommitted`); while the marker is missing or below that block, C
is that block (located by its stored header; a missing header waits). Blocks
between the two resolve by walking C's ancestry (the canonical rows above
the lowered marker are truncated); an unresolved link waits. The floor
retires once the marker reaches C's height. A C that failed or whose set is
not exact is not used (only the marker). The two must agree: a verified
restart C off the marker's chain (above it not extending it, at its height
another block, below it not its ancestor) refuses the start
(`ErrRestartCommittedConflictsMarker`,
`TestRestartCommittedQCMustExtendMarker`); a side the stored headers cannot
decide passes and the vote rule waits on it.

**Condition 8.** `qs-replay` refuses every Profile-1 datadir
(`offlineguard.RefuseOnProfile1`), follower or validator: its marker pin has
no CommitQC.

**Walk.** The engine's hash-bound parent links (importedParents plus a
1,024-link window, the perf branch's `N42_FLOOR_LAG_HEADERS`, always on),
then stored headers. Bound: 4 x 64 + 1,024 steps; past it, wait.

**Not ported.** The perf branch also stopped a Decide or CommitQC whose
block refuses from committing locally. On main the chain's commit-conflict
check refuses such a commit and the safety halt stops the node
(`safety_halt.go`); skipping the local commit would bypass that halt, so
the commit path is unchanged. That covers it only in part: the
commit-conflict check passes when the ancestry is not local, when the gap to
the marker exceeds 4,096 blocks, or when there is no marker;
`N42_SYNC_LEGACY_COMMIT_REWRITE=1` turns it off (refused on Profile 1); the
halt is in memory only, and the engine has already committed internally.
See docs/OPEN_ISSUES.md.

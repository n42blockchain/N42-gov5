# Open issues

Known defects and deferred work that no round or commit has resolved yet.
Each entry names the evidence, the blast radius, and what "done" is. Newest
first; move an entry to the commit that closes it, do not delete it here.

## CP1 export from a running node can fail once on a race between the applied head and the canonical chain (2026-12-16, open, fail-closed)

- Seen on cell 4391 (n42-26-only Profile-1 test cell, fresh test genesis), exporting with `n42-reth-state-dump` (main 121eaab1a) from a RUNNING gov5 follower at head ~107: `canonical block 107 does not extend pivot 106 56df097a…` (internal/snapshotjoin/anchor.go:286, same line on the pin 3fc75ccb). A retry a few seconds later succeeded; six more exports on the live node all succeeded. Not investigated; likely the QMDB applied marker (the pivot) and the canonical-chain read are taken in different read transactions while the node advances.
- Fail-closed: the export stages its files and renames them into place only after the root and anchor checks pass (internal/snapshotjoin/export.go:69, :77), so a failed export publishes no bundle.
- The cutover exports from a RUNNING node on purpose: OPERATORS_CHAIN94_N7_CUTOVER.md, step G4 (line 604, "从运行中的节点 0 导出状态包"); the launcher refuses a stopped node0 (gov5-n7-launcher.sh:202) and creates `<ROOT>/bundle` before running the tool (:203), so after this error the directory exists (empty) and a plain re-run is refused with "exists". Runbook rule needed for G4: on this error, check that `<ROOT>/bundle` is empty, remove it, re-run `export`; never use a bundle from a run whose export output printed this error.
- Evidence: /data2/gov5-work/cp1-cell4391/ (export-q1.out; node log node/log/n42.log).

## Cross-client evidence: a gov5 follower syncs from n42-26-only members (2026-12-16)

- Cell 4391 (chain 4391, Profile 1, test genesis 0x4843f79a…832c66, four n42-26 members listening on 127.0.0.1:39500-39503). A gov5 main-binary (121eaab1a) non-validator follower with no keys, `--p2p.peer` to the members and `--p2p.no-discovery`, logged "hotstuff decide follower: verified peer tip commit QC, catching up", then committed as follower at the cell's 1 block/s up to 159.
- Its CP1 export: P=112, Q=113 (= P+1), anchor QC view 135, headers down to 1, self-verify OK; that exporter gave P+1 whenever a stored QC named it, and a later block otherwise (rehearsal B: 1 of 1,168 blocks, beside a view gap); since 2026-12-22 P+1 is required by default.
- Logs: /data2/gov5-work/cp1-cell4391/node/log/n42.log, run.log; bundle: /data2/gov5-work/cp1-cell4391/bundle-q1/ (sha256s in bundle-q1.sha256).
## Package-global hotstuff metrics race with several Services in one process (2026-12-16, open, tests only)

The hotstuff gauges are package globals (internal/consensus/hotstuff/
metrics.go:186 updateMetricsBlockCommitted, :200 updateMetricsViewChanged)
and the vendored victoria-metrics Counter.Set reads its value without
atomics before its atomic store (ledgerwatch/victoria-metrics v0.0.4
counter.go:66). Seven Services in one test process race there under
`-race`, so zz_allowlist_fleet_test.go (real-libp2p fleets) is built
`!race` and runs only in the ordinary full run. A node runs one Service
(one writer), so production is not affected. Done when: the gauges are
per Service or Set is race-free, and the build tag is removed.

## Consensus gossip flood, phase 2: what the connection allowlist does not cover (2026-12-16, open, branch `feat/p1-allowlist-min`)

Phase 1 (RULING-flood-phase1-connection-allowlist-2026-12-16, split
ruling) makes a Profile-1 validator accept and dial connections only with
configured peer ids (internal/p2p/allowlist.go): the consensus members,
the operator's own relays and followers (`--p2p.allow-peers`), the static
peers and the relay node. A peer off the list has no connection, so no
stream. The direct streams also take input from members only
(member_gate.go). The gossip path is main's: the topic validator decodes
only, at pubsub's default concurrency. Left for phase 2, under one
cross-client spec:

1. **A configured peer flooding** (a byzantine member, a compromised
   relay, or an old-version member relaying a flood). It is on the list, so
   its gossip reaches the validator's pubsub and is checked only by the
   engine after delivery; it competes with honest messages for pubsub's
   validation queue and throttles (item 4).
2. **Carried certificate fields outside the signing root**: Proposal
   JustifyQC, PrepareQC and TxRootHash; Vote and CommitVote HighTC;
   Timeout HighQC and HighTC; NewView TC (interop_v4.go:124-150 signs only
   view, block hash and the zero changes hash). A relay can re-wrap a
   signed message with another carried certificate; gossip has no
   verify-before-forward and no one-copy-per-signed-content rule.
3. **A signed hello**: peers are admitted by peer id only; nothing binds a
   peer id to a validator key on the wire.
4. **go-libp2p-pubsub v0.19.0 order, pre-existing upstream**: in
   handleIncomingRPC (pubsub.go:1494) the RPC inspector (:1496), the
   subscription filter, AcceptFrom and the blacklist checks (:1603, :1610)
   run first; then rt.Preprocess (:1579) sends IDONTWANT for messages of at
   least 1024 bytes (gossipsub.go:876-911) before validation; then
   pushMsg -> val.Push drops the message when the validation queue is full
   (validation.go:257, RejectValidationQueueFull, before the seen mark), and
   after markSeen (validation.go:329) the global (:375) and per-topic (:418)
   validation throttles drop it (RejectValidationThrottled). A message
   dropped at the throttles was already marked seen and IDONTWANT was
   already sent: the honest copy that follows from another peer is not
   taken. With the allowlist only configured peers can fill those queues
   (item 1).
5. **The allowlist is checked after the Noise handshake.** InterceptSecured
   needs the authenticated peer id, so a refused peer still costs a TCP
   (or QUIC) accept and a full handshake; InterceptAccept has no peer id.
   A source-address limit or a host firewall (R7) is the only bound today.
6. **H3: the late path hands unverified messages to the engine.** A stale
   message inside the late window is queued by the topic validator and
   delivered by lateGossipLoop (gossip_validator.go:398-408) to
   processConsensusMsg without a signature or certificate check; the
   engine's late paths (checkLateVote, checkLateCommitVote,
   checkStaleProposal, TC recording) are its only check.
7. **A re-wrapped Timeout's HighQC is discarded before adoption.** The
   engine drops a timeout whose (sender, signature) it already collected
   (timeout.go:237, timeoutCollector.HasSignature) before it looks at the
   carried HighQC. A copy whose signature matches an earlier one but
   carries a higher, valid HighQC is lost; with item 2 a relay that first
   delivers a copy with a stale HighQC hides the real one.

Done when: a cross-client spec covers items 1-3, 6 and 7 and the
validator path has a test for each; items 4 and 5 are either fixed
upstream or bounded by that spec.

## Inbound queues drop, and a dropped commit output may leave a member's execution head stalled (2026-12-15, open, liveness not safety)

Found by reading gov5 main 402823c6, after n42-26 saw a member's execution head stay stuck until restart when a
bounded inbound queue overflowed under an empty-block storm. The pin 3fc75ccb has the same mechanisms; differences
are noted below. Not reproduced on gov5 yet; a test on main and on the pin is in progress.

Queues that drop when full:
- Engine output channel `outputCh`, capacity 1024 (`internal/consensus/hotstuff/adapter.go:193`). `emit()`
  (`engine.go:~2151-2165`) sends without blocking and drops on full: Error log for critical outputs, Warn log,
  counter `mxOutputDrops`. The consumer is one serial loop that runs `CommitToCanonical` and `persistState`
  inline (`service.go:~930-1100`), so a slow commit backs the channel up.
- Consensus pubsub subscription, buffer 16384 (`service.go:~1501-1535`). go-libp2p-pubsub drops on full,
  visible only in a pubsub Info log, with no N42 log or counter.
- Late-gossip queue, capacity 4096 (`gossip_validator.go:~299-302, 381-384`). Dropped silently.
Block bodies have no dropping queue.

Cost of a dropped `OutputBlockCommitted`: `handleOutput` never runs `observeCommittedExecution` /
`requestCommittedCatchUp` (`service.go:210-301`) for that block. Nothing retries that hash. Recovery relies on
the next commit's range catch-up (`CatchUpTo`) and the 8 s `catchUpTick` toward the highest peer-advertised
height (`internal/sync/service.go:300`, `rpc_catchup.go:726`).

Suspected permanent-stall path: `CatchUpTo` returns early when the target is at or below
`currentBlockNumber(chain)` (`internal/sync/rpc_catchup.go:123`, `sync/block_number.go:30-35`,
`chain.CurrentBlock()`). If the current block has moved past the hole, no range is requested and the missing
body is never fetched. Unconfirmed: whether `CurrentBlock()` is the canonical or the applied head.

Gossip is enqueued before any signature or validator check. The profile-1 topic validator checks decode,
size (64 KiB), field ranges and justify only. The per-peer limiter `consensusMsgLimiter` exists only on the
AM42 `consensus_msg` stream, not on gossip, and is absent at the pin (as are the future-buffer per-sender
caps). One peer publishing fast enough can fill the subscription queue.

Tested 2026-12-16 on main 402823c6 and the pin 3fc75ccb, default profile (tests only: branches
`test/liveness-drop-commit` 2e3d9125a and `test/liveness-drop-commit-pin` 4442cc25f; 4 real engines and a real
Service in wall time, the member's chain/sync modelled from blockchain.go and sync, chain and sync also tested for
real in their own packages). Result, same on both: the member recovers by itself; a single-source flood degrades
but does not stall; restart works.
- Dropped `OutputBlockCommitted`: the canonical head passes the block 250 ms after the drop (body held) or 252 ms
  (body fetched by hash). Body withheld 20 s: no Round-1 votes meanwhile; applied 5-7 ms after release.
- On QMDB chains the early return cannot leave a permanent hole: the applied-lineage guard refuses to move the
  canonical head past an unexecuted block, so `CurrentBlock()` (the canonical head) stays below the hole.
- Hazard, non-QMDB HotStuff chains: the canonical head can pass a block that was stored but never executed, and
  `CatchUpTo` and the 8 s tick stay silent until a higher target appears; range catch-up steps back and fills
  the hole once the network moves on. Asserted as current behaviour in
  `TestLivenessCatchUpToEarlyReturnLeavesHoleBelowCanonical`.
- Single-source forged-gossip flood, 20 s (model of the 16384 subscription queue, not libp2p): the member keeps
  voting but lags a median ~3 s (max 4.6 s), 3-4% of honest messages are dropped, nearly every view it leads
  times out, and the network makes ~27% fewer blocks; back in step 2.8-4.5 s after the flood.
- Restart on the same datadir from behind: network head reached in ~0.27 s, first vote in a view above the
  journal's last view, no double vote.

Profile 1, tested 2026-12-16 (main `test/liveness-drop-commit` ef2dd3550, pin `test/liveness-drop-commit-pin`
10f84637f; engines in Profile 1 mode, the member's real Service with the durable commit-vote gate; identical on
both): body withheld 20 s: 0 Round-1 and 0 commit votes during the outage and 0 votes for unexecuted blocks over
the run (the default profile signed 60 commit votes for unexecuted blocks), applied 12 ms after release, voting
again after 242 ms. Restart from behind: head after ~266 ms, first vote above the journal after ~257 ms, no double
vote. Restarted leader with its proposal journalled: `ProductionRefused` gives `already_voted_view` for a
different block (the same block may be re-pushed); a different block forced into the engine produces no proposal.
Not exercised in-process (they need a sealed Profile 1 header): the `sealed_view_reserved` seal rule,
`VoteGateHeaderCheck` refusals and the Profile 1 view timer; these were exercised with real restarts in the n7
joint rehearsals. Operator rule: R8 in `docs/CHAIN94_OPERATOR_RULES.md`.

Open: the flood degradation (pre-queue sender checks, a per-peer bound on gossip, own messages never dropped for
relayed traffic, verify before forward). R7 stays in force until then.

## Retained empty QMDB account leaves: rule "retained_empty must be 0 at every export" (2026-12-14, backlog)

A QMDB account leaf with value 0x00 (Initialised, nonce 0, balance 0, no code) whose plain `Account` row is
gone gets no state.jsonl row. `VerifyExportCoverage` (internal/snapshotjoin/jsonl.go) counts it as "retained
empty". gov5 reads the plain table, so such an address reads as absent. A block that creates it and leaves
it empty makes gov5 emit a delete op, which removes the leaf. A client without that leaf emits nothing, and
the two roots differ.
Current pin data holds none: at the 14,700,568 bundle, rows + slots = qmdb_live_leaves with 0 empty rows.
rs and 26 refuse an init with retained_empty > 0; gov5's export prints the counters and, since 2026-12-22, fails when it is not 0.
gov5's import refuses it too (2026-12-22): every empty-account leaf must have its state.jsonl row.

Open (backlog): trace which code path could ever write an Initialised empty account that survives a block
(`ComputeRoot` writes a leaf for it because `isAccountEmpty` requires !Initialised). Rule until then:
retained_empty must be 0 at every export.

## Portable snapshot: a dead last twig can overstate the next slot (2026-12-22, open, low)

The QMDB root does not commit to `qmdb_next_slot`. `ImportPortableSnapshot` refuses kind-2 records with a zero
leaf hash, which closes padding by single slots. One case is left: if the last, partly filled twig holds no live
slot, a kind-3 record with the same leaf root claims all 2048 slots under the same root. The importer cannot
tell, and the follower appends at other slots and stops with a state_root mismatch at a later block. The last
block of a normal chain appends live leaves, so the case needs every slot of the last twig to be dead.
Mitigation: compare `qmdb_next_slot` and the file digests with a bundle of the same pivot from a second operator.

## state.jsonl rows are limited to 64 MiB on import (2026-12-22, open)

`importState` reads the file with a `bufio.Scanner` capped at 64 MiB per line, and the exporter has no such limit.
A storage slot takes about 138 bytes, so an account with more than roughly 480,000 slots exports, but the import
refuses it ("token too long"). Fix: read a row's storage as a stream instead of a line.

## EEST cross-client fixtures are not run by the full test log (2026-12-14, open, no action now)

`tests/eest_state_test.go` and `internal/api/eest_blockchain_test.go` skip unless an extracted EEST
fixtures directory is set (`eest.EnvDir`), and the full log sets none, so no Ethereum cross-client fixture
runs on main or on the pin. For Profile 1 the fixtures would have to be the Amsterdam (Glamsterdam) fork set:
EIP-8037 state gas, EIP-8038 access costs and EIP-2780 are what Profile 1 executes from genesis. Only the state
tests apply as-is. The blockchain tests do not, because Profile 1 headers carry the parent's execution
results (k = 1) and extraData is the config digest (AM39), so their block hashes and roots cannot match.

Done when: a pinned Amsterdam EEST state-test release is fetched by a script, its sha256 is recorded, and
the full log runs it on main.

## A lowered persisted lock is not detected at restart (2026-12-13, pin 3fc75ccb and main, open on the pin by decision)

The HotStuff-2 vote rule (`IsSafeToVote`,
`internal/consensus/hotstuff/round_state.go`) compares only the justify QC's
view with the locked QC's view. At restart the persisted lock is installed
as stored. The record has no checksum, and nothing checks the lock against
the journalled commit vote (`LastCommitVotedView`/hash).

Failure case: the lock is replaced by an older VALID QC while the vote
journal stays intact, in practice a partial restore from an old copy. A
Byzantine leader can then get the restarted validator to vote for a sibling
of an already committed block. Normal operation cannot lower the lock:
`mergeQCMonotonic` keeps the higher view. Random damage does not produce a
valid older QC.

Decision (owner, 2026-12-13): no re-pin. Pin 3fc75ccb stays for the chain-94
cutover, and the gap is carried by operator rules R1 and R3 in
`docs/CHAIN94_OPERATOR_RULES.md` (never restore consensus state from a copy;
start from a shell with no `N42_*` variables).

Fix on main: a start-time guard that refuses when
`LastCommitVotedView > L.view`, or when the views are equal and the hashes
differ, on branch `fix/lowered-lock-restart-guard`. It goes through the
normal merge path with an independent review.
`pin-candidate/lowered-lock-guard-3fc75ccb` is kept as a record only and is
not built. A consensus-record checksum is a follow-up.

## Legacy-path replay resume with TreeType mpt or bmt panics in the state root (2026-12-13, open)

Reported by the independent review of 65459ced1 on 2026-12-13
(`/data/n42-build/audit-notes/gov5-65459ced1-witness-review-duet-2026-12-13.md`,
finding 6). On the test fixture, the legacy replay path (`engine_v2.go`, not
Profile 1) with the default `TreeType: "mpt"`, and with `bmt`, panics in the
state-root computation when a target is resumed from block 3 to block 6
(`empty branch data read during unfold` for mpt, `bmt: missing node` for
bmt). It happens with `--block-witness` on or off, and it reproduces on the
parent commit `65459ced1^`, so 65459ced1 did not introduce it. `qmdb` is not
affected, and Profile 1 uses qmdb.

Blast radius: only resuming an interrupted or extended legacy-path replay
with mpt or bmt. The reviewer did not trace the root cause and did not test
on real data (fixtures of 6 to 140 blocks, transfers plus one contract
creation).

Done when: a legacy-path resume 3 -> 6 with `TreeType` mpt and bmt completes
and matches an uninterrupted run, with a regression test.

## qmdb root flakes under check mode: main clean, ShardApply (perf-only) fails (2026-12-15, closed for main and the pin)

Suspected flaky QMDB roots (random hash mismatches in lib/qmdb tests, first seen on
perf/g5-s2 in check mode, unpinned) were tested in two gov5 BUILD turns. Main
402823c6 lib/qmdb: 160 full-package runs under load (8 parallel lanes plus the
commitment tests), 80 unpinned and 80 pinned to cores 0-98,100-226,228-255,
0 failures. Turn 1 (4 tests per process) also had 0 failures on the clean set,
on core 99 alone and on core 227 alone. The only failure reproduced is
TestShardApplyEquivalence, perf-only code (lib/qmdb/shard_apply.go on
perf/g5-s2, absent on main and the pin): 1 of 64 unpinned full-package runs
(sharded/hist=false/n6000/w32, sibling block 1: seq c82370521bb55756 != sharded
69775f8bcdec7afd), 0 of 64 on the clean set. Evidence:
/data/blockchain/gov5-work/flake/turn2.log and flake/G/l1-i8.log. The perf
follow-up (CPU 99/227 vs clean set at w32, -race) stays on perf/g5-s2.

Perf follow-up result (2026-12-16, turn 3 plus a -race run, ShardApply w32 only): not resolved, perf-only.
Never on the clean set (0/668), never on CPU 99 or 227 alone (0/889), never under -race (0/100); 2/568
unpinned (flake/T3-unpinned/l5-i6.log: block 7, seq 644a682867760a31 != sharded 7b3b43cc06698031); not
significant. A gov5 perf figure produced with shard apply on is quotable only if its leg ran pinned to the
clean set and a complete serial replay of its loaded blocks shows 0 mismatches. Details:
/data/n42-build/perf/gov5/REPRO.md.

## The QMDB scalar fallback has never compiled on amd64 (2026-12-15, open, test gap)

`lib/qmdb/simd_noasm.go` is the scalar path for `!amd64 || purego`, but the three
amd64 assembly files had no build constraint, so `go build -tags purego ./lib/qmdb/`
on amd64 failed ("prefetcht0 defined in both Go and assembly"). The scalar
hashNode / hashNodesRun / leaf paths are therefore untested on this box: no CI run
and no equivalence test has ever executed them against the AVX2 / AVX-512 kernels.
Branch fix/qmdb-purego-build makes the package build under purego (constraint on
each .s, avo generator emits it). Done = that build fix merged plus a CI step that
runs lib/qmdb under `-tags purego` and compares roots with the SIMD build.

## A re-sent own Timeout after restart counts only through gossip loopback (2026-12-14, open, minor)

After a restart with view v recorded as timed out, `sendTimeout` takes
the repeat branch (`internal/consensus/hotstuff/timeout.go:65-128`), which
emits Timeout(v) but never adds it to the member's own collector; only the
first send does (`processOwnTimeout`, `timeout.go:198`). The member counts
its own signature only when gossipsub delivers its own publish back to its
subscription and the receive loop hands it to the engine.
`TestRestartResentTimeoutCountsOwnSignatureViaGossip`
(`restart_timeout_loopback_test.go`) passes with that loopback; with
publishes dropped the TC does not form.

Blast radius: liveness only. If gossip publishing fails and only the AM42
direct copies leave, the member does not count itself and cannot form
TC(v) locally with exactly 2f other Timeouts. Peers still count its
Timeout, so the fleet forms TC(v) elsewhere and the member follows it.

Done when: the repeat branch adds the member's own Timeout to its
collector (as the first send does), and the test passes with publishes
dropped.

## Restart does not verify the committed QC once the validator set has changed (2026-12-14, open)

The restart check of the last committed QC C (`planRestartLocked`,
`internal/consensus/hotstuff/am50_restore.go`) and the record merge's
preference for the copy of C that verifies (`committedQCMergeCheck`, used by
`openVoteStore` in `vote_store.go`) both verify only against a validator set
known exactly (`ExactValidatorSetForView`). Review findings C and E of the
duet restart report (2026-12-13), fixed on fix/restart-committed-qc-verify,
leave two limits:

- A C at or below the persisted view is skipped when its set is not exact,
  which covers every view in epoch >= 1 without a held set change. It is
  installed unchecked and unmarked, as before. Marking it instead (the AM50
  path used for C above the view) would refuse production at every restart
  in a later epoch.
- `openVoteStore` merges the vote store into chaindata before
  `recoverEpochState` restores the epoch state, so the merge check sees the
  engine's start-up epoch state. For views past epoch 0 it reports "not
  checked" and the incoming copy is kept, as before.

Each skip logs a WARN (`committed QC NOT verified`, reason `set-not-exact`)
and counts `hotstuff_committed_qc_unchecked_total`
(`TestCommittedQCUncheckedInLaterEpochIsReported`).

- The restart raises a persisted lock below a verified C to C (review R3,
  `hotstuff_restart_lock_raised_to_committed_total`), and replaces a lock at
  C's view that names another block by C (C+E follow-up ruling (b),
  `hotstuff_restart_lock_replaced_same_view_total`). A C whose set is not
  exact is not verified, so it raises and replaces nothing and leaves no
  mark: a record whose lock is below such a C keeps that lock. After a
  same-view replacement the view-only vote rule still accepts a child of
  the old lock's block justified by the old same-view QC (that QC exists
  only with more than f equivocating signers;
  `TestRestartLockReplacedSameViewOldBlockChild` records it).
- A same-view replacement over a record whose commit vote names the old
  block journals lock = C next to that vote, and the restart lock guard
  refuses the next start (on purpose; it needs more than f equivocators or
  a damaged lock to arise). Operator consequence: the member stays down and
  is rebuilt by sync under runbook R5
  (`TestRestartLockSameViewReplaceThenGuardRefusesNextStart`, torn-journal
  variant `TestRestartLockSameViewTornJournalCommitVotedRefused`).
- C is verified in the commit signing domain only: a Round-1/Prepare QC in
  the record's committed-QC field is not C and raises or replaces nothing
  (`TestRestartPrepareDomainQCIsNotCommitted`). Every runtime writer stores
  a commit-domain certificate (tryFormCommitQC, Decide).

Blast radius: a damaged C can be installed and served (commit_qc/1) until
the next commit replaces it. Votes: with a lock below an unexact C, the
view-only vote rule lets a Byzantine leader get one sibling vote of the
committed block from the restarted member (duet review task 20,
2026-12-15, run). One sibling vote possible; not Profile 1 / chain 94
(fixed membership: every set is exact there, so C is always verified and
the lock always raised).

Done when: the epoch state is restored before `openVoteStore` merges, and
the set of every committed view is known exactly at restart (persisted per
epoch), so both checks verify C in any epoch and the counter stays zero on
a clean restart in epoch >= 1. The sibling-vote case is closed separately by
the committed-head vote rule port (every vote must extend the
HotStuffCommittedHead marker, `docs/design/committed-head-vote-rule.md`),
which does not depend on verifying C at restart.

Update 2026-12-16: the sibling-vote case is closed on branch
`feat/committed-head-vote-rule`: the unexact-C sibling and the same-view
residual both get no vote there
(`TestCommittedHeadRuleRefusesUnexactCSiblingVote`,
`TestCommittedHeadRuleClosesSameViewResidual`). What stays open in this
entry is the verification itself (liveness and serving).

## Committed-head vote rule: review notes left open (2026-12-16, branch `feat/committed-head-vote-rule`)

- **The local-commit refusal of the perf branch is not ported, and the
  replacement covers it only in part.** On main a Decide or CommitQC whose
  block conflicts with the committed chain is stopped by
  `commitConflictsWithFloor` (`internal/commit_conflict.go`) and the safety
  halt. As it stands that check passes when the target's ancestry is not
  local (:112), when the gap to the marker is above 4,096 blocks (:107), or
  when there is no marker (:52); `N42_SYNC_LEGACY_COMMIT_REWRITE=1` turns it
  off entirely (:48). That switch is refused on Profile 1: every
  `N42_SYNC_LEGACY_*` variable is in `profile1ForbiddenEnvPrefixes`
  (`params/profile1_env.go:57`), enforced at start
  (`internal/node/node.go:810`). The halt is in memory only, and the engine
  has already committed internally when the chain refuses. It is a reaction
  after a safety failure, not a prevention.
- **Wait budget not tied to the view timeout.** The committed-head wait is a
  fixed 300 x 20 ms (about 6 s, `chRetryMaxAttempts`), whatever the
  pacemaker's view timeout is.
- **Read transactions under the engine lock.** The worst-case walk (4 x 64 +
  1,024 steps, two reads per stored header plus the marker) opens about
  1,280 read transactions while `e.mu` is held. Correct, but a latency cost
  on a deep walk.
- **offlineguard on a datadir with no stored genesis.** `offlineguard.Inspect`
  treats a datadir with no stored genesis or chain config as not Profile 1
  (`internal/offlineguard/guard.go:96-103`), so `qs-replay` is not refused
  there.
- **Every member pulled back at once serves no ranges above genesis.** The
  startup alignment no longer moves the marker; a Profile 1 node whose
  canonical span was pulled back serves no block ranges above genesis until
  its next commit rewrites the rows. If every member is pulled back at the
  same time, no member serves ranges until the network commits again.
- **Undecidable restart-C-versus-marker cases pass.** When the stored headers
  cannot decide whether the verified restart C extends the marker,
  `checkRestartCommittedAgainstMarkerLocked` lets the start go on, and the
  higher of the two (C alone, when it is higher) is then used as the rule's
  committed point.
- **Not yet run on real data.** Before this rule can be part of a pin set it
  must pass the baseline on replay-output data (rehearsal copy and rehearsal
  keys, never t-final): a 7-member fleet starts, every member verifies the
  same C from its record with no marker, votes and commits, and the marker
  appears after the first commit; plus one member rebuilt by sync under R5
  into that fleet. The gov5-only half (2 gov5 members + follower on replay
  output, the other five at the pin) can run before rs and n42-26 have the
  rule.
- Closed on the branch (2026-12-16): the startup alignment no longer writes
  the marker; a verified restart CommitQC stands in for a missing marker
  (replay output carries none) and must lie on the marker's chain.

## Consensus record checksum (2026-12-13, open, follow-up to the restart lock guard)

- Not done: the HotStuff state record (chaindata and the separate vote store) carries no checksum; follow-up to the restart lock guard (`restart_lock_guard.go`), which only catches a lock lowered below the journalled commit vote.
- Pin 3fc75ccb only: recoverState installs the persisted lock only when the record view > 1, so a member that commit-voted at view 1 restarts with the genesis lock and the restart lock guard passes it. Fixed on main; not reachable at chain 94 heights.

## Three state readers look at storage slots 0 and 1 only (2026-12-31, open)

A contract may not be created at an address that has storage (EIP-7610). The parallel executor, eth-el with `--hashed-canonical` and eth-el on a snapshot cannot list the slots of an address and look at slots 0 and 1 only. Such an account (storage, no code, nonce 0) comes only from before Spurious Dragon or from a genesis. Profile 1 refuses the parallel executor and is not affected; the readers have to be mended before that refusal is ever lifted.

## Parallel execution differs from serial: real defects found (2026-12-14, open; the 2026-12-13 "write sets match" note is superseded)

`TestCoreTProcessParallelMatchesSequential` in
`internal/coreT_parallel_processor_test.go` (3f953f07e, 2026-10-02) logs a
"KNOWN DEFECT": serial and parallel post-state roots differ for 4 senders
issuing 2-3 plain ETH transfers each, several to a shared recipient, plus a
duplicated-recipient pair. That claim is a harness artifact. The test reads
both roots with `ibs.IntermediateRoot()` over a `NoopWriter`. On the
`ProcessParallel` side that call hashes nothing and returns
keccak256("") = 0xc5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470
for every block. The serial side returns a real root, so the two always
differ, whatever the parallel path actually wrote.

Corrected comparison (perf/g5-s2, 377b9e147 and f71e24017): both paths
commit through a recording writer, and the test requires equal account and
storage write sets, with a non-empty serial set. It passes for the coreT
block and for 10 shapes in `internal/w2_parallel_test.go`:
- 5 ERC-20 shapes: independent, hot recipient, chain, repeated sender, mixed;
- 5 ETH-only shapes, including the exact coreT pattern.
The coreT fixture also had an order dependency: run alone, it opened its
database before the N42 table config was set and failed with
"permission denied". f71e24017 fixes that as well.

Superseded (2026-12-14). An outside random differential, serial `Process` vs `ProcessParallel` on
perf/g5-s2 f71e24017 (171,000 blocks, three rule sets), found real parallel != serial defects.
Summary: `/data/n42-build/audit-notes/gov5-parallel-vs-serial-diff-duet-2026-12-14.md`. Its patch is not yet received.
Pure-transfer blocks showed no difference. Mixed blocks showed three classes; serial is the reference:
1. An EIP-7702 delegation clear (authorization to the zero address) is lost on the parallel path:
   the nonce advances, the old delegation code stays. Suspected cause:
   `internal/parallel_processor.go:1887-1889` (`if value != nil`) drops the nil-code write.
2. Pre-Cancun SELFDESTRUCT followed by a credit in the same block: parallel keeps the old storage.
   This affects history replay below Cancun only.
3. A reverted write whose slot ends equal to its pre-block value: serial hands it to the root,
   parallel does not. NOT a Profile 1 issue: on Profile 1 the root drops every slot whose block-end
   value equals its pre-block value (D5, `IsStorageNetChange` forced by `IsProfile1`,
   `rootStorageKeys` in `modules/state/intra_block_state.go`). It applies only to rule sets
   without `StorageNetChangeTime`.
Also: 8 tests compare keccak("") instead of a root on the parallel side (TestExecLeanBuildDifferential,
the parallel groups of TestFrameBlockMatchesTxBlock and TestFrameBlockSkipRule,
TestTransferFastPathMatchesEVM, TestTransferFast2Equivalence, TestTransferLanes*). They must compare
real roots or write sets.
Classes 2 and 3 re-checked on main 2026-12-22 with that differential, now `TestParallelRandomDiff`
(seeds 1..400, before the fix below): 151 of 400 blocks differ before Cancun, 153 of 400 under Osaka
without `StorageNetChangeTime`, none with it.
Fixed 2026-12-22:
- class 1: the parallel writer applies a delegation clear;
- classes 2 and 3: `parallelRulesUnsupported` (`internal/parallel_processor.go`) sends every block before
  Cancun, without the storage net-change rule, or under Glamsterdam to the serial path, for imports
  (`ProcessParallel`) and for the builder (`BuildParallel`). The parallel path itself is unchanged there.
- a zero deferred fee credit no longer creates an absent fee recipient.
- found by the second review (2026-12-22, `REVIEW-parallel-serial-parity-fcdf25831-20261222.md`), each with a
  regression test that fails without the fix (`internal/parallel_block_rules_test.go`; for `balTime` a case in
  `internal/parallel_rules_test.go`, which tests the fallback, not the hash):
  transactions did not see the block-start system writes (EIP-4788, EIP-2935), so a valid block could be
  rejected and an invalid one built; the block's shared gas pool was not enforced, so a block serial rejects
  could be accepted (chains without deferred execution); a block under `balTime` did not run serial, so the
  access list hash was not checked; a zero fee credit left a stored empty recipient alive before Prague.
- found by its delta review: a zero fee credit no longer drops an existing recipient from the root on a chain
  with the storage net-change rule but without the unchanged-account rule (introduced by the first fix, never
  on main); of two faults in a block the first in transaction order is reported, as on the serial path.
Measured on b3f411883 (before the last two fixes above), the differential shows no difference in state root or stored rows: 4,000 mixed blocks under
Osaka and 4,000 under Cancun, both with the net-change rule (up to 60 transactions each; about 5% of them
fall back to serial). Rule sets without that rule run serial, so the comparison says nothing there. Receipt
metadata and the set and order of writer calls still differ; neither enters a root. Not covered by any
serial/parallel test: blob transactions, EIP-6110 deposit logs, EIP-7251 requests, sequences of blocks.
Profile 1 refuses both switches at the start: `--parallel-evm` and, since 2026-12-22,
`N42_MINER_PARALLEL_FILL` (the builder's use of the same executor).
perf/g5-s2 is a research branch and will not be merged as a whole. Anything that goes to main is
ported commit by commit under a separate ruling.

Still open:
- `internal/ethel` has a parallel executor of its own (`ethexec --parallel-evm`). By reading (same review): it
  too gives each transaction a full gas pool and then checks only the sum, and its refusal of Prague blocks
  tests a block number against a timestamp, so it does not fire on timestamp forks. Not tested, not fixed.
- No serial replay of real high-load blocks has yet compared roots
  (perf track, in progress).
Until these close, keep `--parallel-evm` and `N42_MINER_PARALLEL_FILL=1` off
wherever roots must match another client.

Live chain 94 does not use the parallel path. The startup refuses
`--parallel-evm` on Profile 1 (`internal/node/profile1_startup.go`
`checkProfile1ParallelEVM`). `ProcessParallel` falls back to serial
`Process`, and `BuildParallel` returns `ErrParallelNotApplicable`, for any
Glamsterdam header (`internal/parallel_processor.go`); Profile 1 maps
`amsterdamTime` onto Glamsterdam. The chain-94 genesis files have
`n42Profile = 1` and `amsterdamTime = 0`, and the frozen launcher sets
neither switch (checked by the perf coordinator on 2026-12-13).

The in-repo chain-94 specs (`params/chainspecs/mainnet*.json`) carry no
`n42Profile` and no `amsterdamTime`. Starting a chain-94 node from them
would bypass every Profile-1 guard above, so they must not be used to
start a chain-94 node.

## n42-drop-witness: holder check and symlinks (2026-12-10, n42-52 review, open)

1. The start-up holder check (`scripts/replay-drop-witness.sh`) looks only
   for processes holding the source `mdbx.dat`; a process holding only a
   side file of the datadir is not detected. The single read transaction
   still gives the copy and the verify one snapshot of the MDBX tables.
2. Symlinks in the source datadir are copied as symlinks (verbatim target),
   not followed; a relative or absolute target may point back into the
   source datadir.

Neither affects the accepted `t-final-nowit`. Fix before the tool is used
on datadirs with side-file writers or symlinks.

## Snapshot follower: startup canonical repair walks below the bundle header floor (2026-12-10, mxpin2-N7, liveness-neutral)

`repairCanonicalLinkageOnStartup` (internal/blockchain.go) walks the canonical rows from the head down and stops only at a
non-N42H header, a missing header or the 1M cap. A follower built by init-snapshot holds headers only from
`SnapshotBounds.HeadersFrom` (pivot - 255). On its first start the walk writes the empty row at HeadersFrom - 1
(WARN "relinked broken canonical mapping") and then logs ERROR "canonical repair: header missing for canonical block,
stopping"; every later start logs the ERROR again. Seen in N7 at 14,741,490 (P = 14,741,746), on pin 3fc75ccb and main.
No runtime effect: RPC below headersFrom answers -32010, P2P by-range answers "not found" as before, export and expiry
never reach the row. A follower converted to a member would log it on every start (fails the cutover log gate).
Fix: branch fix/canonical-repair-snapshot-floor (stop at HeadersFrom, write nothing, Info), in the AM48 step 3 batch.
Done = merged to main. Evidence: /data/n42-build/mxpin2/N7-follower-floor-row.md.

## Gate list for the next pin set: leader rule and restart paths on pin-written data (2026-12-10, n42-52)

Not a defect; required evidence before the next pin set replaces 3fc75ccb.
- Leader rule ("own block's parent known and equal to the lock, else no proposal"): show the first block a member
  proposes after (a) a start from a pin-written, n7h-derived datadir and (b) a follower-to-member restart (a datadir
  built by init-snapshot that later runs with a key). Done = both cases in a recorded cell or test, named in the pin request.
- Journal compatibility across the pin boundary: a consensus record written by main (fields added after the pin, e.g.
  EntryTC/EntryJC and the AM50 mark slot) read by the previous pin on rollback, and a pin-written record read by main,
  including a record from a validator-set change. Main side: TestAM48PinFixtureLoad (pin-written fixture). The rollback
  direction is not yet proven in a recorded test. Done = a test or cell result for both directions, and the operator
  instruction for a rollback (keep or clear the journal, and the floor that follows).
- Follower-to-member conversion also needs the canonical-repair fix above (log gate).

## P2P-OPEN rows still open on gov5 main (2026-12-10)

Main-only work, none for the cutover pins (which rely on the firewall: consensus p2p only between fleet members).
- Rows 2-3 (verify-then-forward and dedup of consensus carriers on gossip, R1-R5): text RULED 2026-12-09,
  /data/n42-build/audit-notes/rulings/P2P-OPEN-item2-gossip-verify-DRAFT.md. gov5 implementation not started; it shares
  the ingress code with AM48, so it follows AM48 step 3.
- Row 4: the rotor validator-to-peer map is learned before verification (learnValidatorPeer,
  internal/consensus/hotstuff/service.go ~1409-1466). Must learn from verified messages only.
- Row 5: see "Future-message buffer: the global verified cap evicts the lowest view" below. Direct member peering is a
  deployment recommendation, not a protocol assumption (R1).
- Row 7: the adversarial cell (forged Timeout/Vote/CommitVote: no record, no forward; an honest message a forgery tried
  to pre-empt still gets through; a HighQC downgrade copy cannot suppress the honest copy). Not run yet.
- PQ node identity (design input for mobile validators, no change now): a signed discovery record (ENR, 300-byte limit)
  cannot hold a post-quantum signature. Proposal: the record carries a 32-byte commitment to a long-term ML-DSA key, and
  the key is authenticated in the handshake. Consequence: discovery data loses offline authenticity (a record alone no
  longer proves who it came from; only a completed handshake does).
Done = each row closed by a merged commit or a recorded cell, moved to that commit's entry.

## Future buffer: three open liveness gaps, non-profile-1 only (2026-12-09, n42-52 second review of the proposal copies)

Open, already on main, not reachable on profile 1. internal/consensus/hotstuff/engine.go (admitFutureMsg, proposal.go).
- N2: the unknown-set (unverified) bucket has no copy rule and evicts the lowest view. When the next epoch's set is not staged
  yet, 64 non-member variants push the genuine Proposal out of the bucket. Profile 1 always knows its set (p1Set). Bounded:
  replay re-verifies, and the node recovers on a timeout or a QC.
- N3 (earlier finding 5): with 9 or more validators, the total cap (MaxFutureMessages) evicts the lowest-view verified entry,
  now as a whole proposal-copy group, so Byzantine members' far-view slots can push out the next view's genuine group. It
  should evict the highest view instead. Profile 1 (7 x 32 = 224 < 256) never reaches the cap with verified entries.
- N4 (nit): pendingTxRoots is pruned only on import. A copy that arrives after its block was imported re-creates an entry
  nothing consumes; at 64 entries (MaxImportedBlocks) the DA hint is off for every later block. Diagnostic only: the block
  hash commits to the header's tx root, and import validates the body against it.

## Unsigned Proposal fields: relayed copies of one signed proposal (2026-12-09, branch am48/proposal-copies)

The proposer's signature covers only (domain, view, block hash): `proposalSigningMessage` -> `H2V4ProposalSigningMessage(identity, view, blockHash, zero changesHash)`
(interop_v4.go), or legacy `SigningMessage(view, blockHash)`. Any relay can re-send the leader's signed Proposal with other bytes in the
fields below; every such copy carries a valid signature.

| Field | Signed | What a relay can change | What the receiver does (internal/consensus/hotstuff) |
|---|---|---|---|
| View, BlockHash | yes | nothing | signature check |
| Proposer | no, but bound | nothing: must equal leader(view) and its key must verify | leader check before the signature |
| Signature | - | nothing (BLS signatures are deterministic) | verified |
| JustifyQC | no | any other valid QC (stale or a fork's) | future buffer: verified before buffering, below-lock copies dropped, up to 4 copies per (view, sender, block), highest justify view kept; current view: verified + IsSafeToVote, then G3 keeps up to 4 alternative justifies (highest views) and votes with the one the block's recorded parent matches, swap only before any Round-1 vote, full vote rule (extends, G4) at cast time |
| PrepareQC | no | drop it (nil) or put any other valid QC | future buffer: verified before buffering (a bad one drops the copy); used only as a tie-break between copies with the same justify view and the same TxRootHash (the leader's own copy usually has none); current view: adopted only if it verifies (a lock/entry hint; losing the genuine one loses a hint, not the vote) |
| TxRootHash | no | any value | cannot be judged before the body is imported. Damage bounded: in the future buffer the last kept copy of a root is never evicted (cap victims come only from roots held twice, or the whole group goes); a copy with a new root evicts only such a redundant copy; with every kept copy on its own root the justify view decides (rankable at ingress: the lowest-justify copy is evicted for a newcomer with a strictly higher justify view, otherwise the newcomer is dropped), so the genuine copy enters unless all kept copies carry a justify at least as high, and those are voted; copies of one signed proposal that disagree on the root cancel the DA expectation (`pendingTxRoots` kept as zero, the check skipped). A relay can only turn the optional DA check off for that block, not fail the genuine block |

Other messages carry unsigned SyncInfo extras (Vote/CommitVote `HighTC`, Timeout `HighQC`/`HighTC`): at most 2 future copies per
(type, view, sender, block); a TC or QC taken from them is verified before use.

The real fix is a proposer signature over the whole proposal: a wire change, candidate for the next wire version, not now.

## F2: a relayed Proposal copy with another TxRootHash fails the genuine block at import (2026-12-09, liveness, firewall-covered)

Before branch am48/proposal-copies, `processProposal` stored `pendingTxRoots[block] = TxRootHash` for every copy (the last copy won),
and the future buffer kept at most 2 copies per (view, sender, block, justify). A copy with a changed TxRootHash (or two, shutting out
the genuine copy in the buffer) left a wrong expected root, so `onBlockImportedAt` returned a DAVerificationError at import and its
vote attempt did not run. Liveness only; reachable only from a gossip peer, and the cutover firewall keeps consensus p2p to fleet
addresses. Present on the pin 3fc75ccb (a current-view bad-root copy after the genuine one fails DA at import). Fixed on
am48/proposal-copies as in the table above (disagreeing roots cancel the expectation; distinct-root slot in the buffer).

## AM48 step 3 (1.5b restore) + AM50: open items (2026-12-09, branch fix/am48-step3-restore)

- **A committed QC above the persisted view that fails its check: closed, nothing to build.** Two outcomes are
  allowed: to refuse the start, or to start at the persisted view without the certificate, with it marked as failed, an
  ERROR in the log and all vote watermarks in force. gov5 does the second (counter
  `hotstuff_am48_committed_qc_fallback_total`). `TestAM48VoteOrderRestartRows` shows for row
  `restart_committed_above_view_unverifiable` that no vote at or below a watermark is signed after such a start.
- **Exactness is strict.** Only fixed membership, the set's activation epoch (tagged record, review F1), or a
  staged set for the epoch its record names when that epoch is next (review F2) are exact; a set carried forward is never authoritative (AM50-1c). On native epoch chains a lock in a carried
  epoch stays marked until superseded, which costs liveness (no proposal from this node) but not safety.
- **Latched node stays down.** After an authoritative later failure the node writes
  `<datadir>/hotstuff-am50-restore-failure` and refuses every start until an operator removes it. If that
  write fails the process exits with status 70 (review F6).
- **Legacy active-epoch records are never exact (review F1).** The active record now names the set's ACTIVATION
  epoch and carries an `am50-activation-epoch` tag. Records written before this change (including vote-store
  records that held a carried epoch) have no tag: their set is restored but no epoch of it is exact, so a lock in
  it stays marked until the next set change writes a tagged record. Liveness cost only.
- **Pin-written L > V repair is not proven (review F5).** The fixture repair subtest covers only the four pin
  cases, all with L.view <= V and C.view <= V. No pin-written record with L.view > V goes through the restore.
  It stays OPEN; it is not faked with a synthetic record.
- **A refused start can still change chaindata on the lock-failure path (review F7).** The profile-1 mark guard
  now runs before openVoteStore merges the vote store into chaindata. ErrRestoreLockFailed does not: deciding it
  needs the restored epoch state, which only exists after the merge. The merge only raises monotonic fields to
  values the vote store already holds durably. Moving the merge after recoverState accepts is left open.
- **A pin downgrade drops the marks (review F8, rollout).** The pin/main decoder (3fc75ccb) ignores bytes after
  the seal slot and rewrites the record without them, and an older binary rewriting the active-epoch record drops
  the activation tag (safe direction). A rollback to the pin followed by a re-upgrade with L <= V then trusts the
  lock unverified. Rollout: do not downgrade a node that logged an AM50 WARN/ERROR; re-check its lock first.
  Review N3: the active record now holds the ACTIVATION epoch, so a pin restart with a persisted staged set can
  hit the pin's own F2 bug (it stages the set for currentEpoch+1 and activates it one epoch early). Chaindata-only
  pin nodes already have it. Rollout: do not roll a non-profile-1 epoch-chain node back to the pin while a staged
  validator set is persisted.
- **mobileverify signs with the validator BLS key outside the latch (review F9).** The mobileverify cohort
  signer (internal/node/node.go) is not gated by the AM50 latch. It is a non-consensus domain, so a latched node
  signing there has no consensus safety impact. Every consensus signing path and Seal are gated.

## AM48 step 3 second review (n42-52, R3-1..R3-4): CLOSED on branch fix/am48-r3-followups (2026-12-10)

Review: /data/n42-build/audit-notes/gov5-am48-step3-r3-second-review-n42-52-2026-12-10.md (main f704c7d0a).
R3-1 is on the list of items that must close before real native (non-profile-1) validators run: CLOSED here.
- **R3-1 MINOR, CLOSED (914d63795).** A stale state-hook snapshot (taken before a valid same-block C' was installed)
  written after the fresh one put the kind-3 mark back onto C'; after a restart C' was not installed, served or used
  as an anchor until a higher commit. The failed mark now carries the condemned certificate's signature in memory
  (never encoded), and another record's mark condemns only that exact certificate. Test:
  `TestAM50StaleSnapshotDoesNotRecondemnTheSameBlockQC` (the reviewer's probe; fails on f704c7d0a with the mark at
  view 8). Residue: a record that the old binary already re-condemned keeps the mark until a higher commit QC.
- **R3-4, CLOSED (914d63795, e673824ee).** The `o.View != qc.View` branch of committedFailed is gone (replaced by the
  signature match above). Test: `TestAM50RuntimeRecheckFailureMarksTheRecordQCFailed` (a runtime re-check failure
  of a kind-2 C writes the kind-3 mark onto the on-disk C; a restart does not install it). Kills the reviewer's M4.
- **R3-2 NOTE, CLOSED (57e01097e).** Vote store and chaindata holding different C at the same view, one side kind 3:
  the unmarked side still wins (no refusal, reason in the `warnFailedCommitReplaced` comment), now with a WARN naming
  both views and hashes and the counter `hotstuff_failed_commit_replaced_same_view_total`. Test:
  `TestAM50StoreDivergenceOnAFailedCommitIsReported`.
- **R3-3 NOTE, CLOSED (1ccfd898a).** sameQC ignores the Signers bitmap on purpose (same view, block and aggregate
  signature = the same certificate); the corrupted-bitmap corner keeps the mark, a liveness/serving cost only.
  Documented in the sameQC comment.
- Mutation results: /data/blockchain/gov5-work/tmp/am48r3/mutations.txt.
- **Open note (n42-52 follow-up review of 8c65850b, no action).** A failed C with an empty aggregate signature gets a
  mark without a signature, so another record's mark cannot name it by signature; it is re-checked at the next
  restart instead. Safe; it costs one restart.
- Follow-up review: APPROVE, under "Follow-up 8c65850b" in the review file above.

## AM48 step 2: prepare-domain QC(V) in a verified higher carrier stays in place -- deliberate interim divergence (2026-12-09)

AM48 FINAL 1.2, no-hold case: a prepare-domain QC of the current view V carried by a VERIFIED higher-view message
(e.g. a Timeout(V+1) whose signature verifies) makes the node send CommitVote(V) and then enter V+1. n42-rs and
n42-26 do that. gov5 (branch am48/adoption-1.2-1.3, `adoptQC` in internal/consensus/hotstuff/adoption.go,
`entersOnEqual` default case, TODO naming B+) keeps the pre-B+ behaviour: the lock is raised to V in place, the
node stays in V and sends no CommitVote. A commit-domain QC(V), a Decide, a view report/cert and a QC above V move
the node on every client.

Mixed vector row: `TestAM48_MixedVectorPrepareQCOfViewInVerifiedHigherCarrier` (am48_adoption_test.go), expected
result per client (gov5 `stay_in_v_lock_v_no_commit_vote`; n42-rs and n42-26 `commit_vote_v_then_v_plus_1`). The
shared JSON vectors in the repo (testdata/am48_vote_order_draft.json) cover AM48 1.5a only and are pinned by
sha256, so the row lives in Go for now.

Closes with B+ in AM48 step 4, which flips the gov5 column and that test.

## AM48 step 2: Decide(q > V) with a failed advance leaves C above the view off profile 1 (2026-12-09, pre-existing)

Second review of AM48 step 2 (n42-52), finding 3. On Decide(q > V), when the OutputBlockCommitted emit succeeds and
advanceToView then fails (only when a crossEpochBoundary emit hits a full output channel), `enterAdopted`'s unwind
(adoption.go) keeps the reported commit C = q but restores L < q and V < q. On a non-profile-1 chain the next
snapshot persists C.view > View and the next start refuses at service.go:1995 ("corrupted consensus state: QC view
exceeds state view"). main did the same with L = C = q. The unwind also does not undo advanceToView's effects
before AdvanceView (closeLedView, the write latch fired as "abandoned", previousPrepareQC, the epoch -- the epoch
case is noted in crossEpochBoundary).

Done when: the snapshot clamps or the start accepts C above the view, or the failed advance is retried before any
snapshot is written.

## Future-message buffer: the global verified cap evicts the lowest view (2026-12-09, pre-existing, P2P-OPEN row 5)

Second review of AM48 step 2 (n42-52), finding 5. `appendFutureMsg` (internal/consensus/hotstuff/engine.go) evicts
the LOWEST view when the verified bucket holds MaxFutureMessages (256). Under profile 1 (7 senders x 32 =
224) it never triggers. With more than 8 validators (non-profile-1), Byzantine members holding 32 far-view slots
each evict honest near-view entries. Liveness only; the node recovers on a timeout or a QC.

Fix: evict the highest view instead. Not changed on the AM48 step 2 branch.

## Unverified non-advancing TC recorded as highest TC (2026-12-09, fix in progress on fix/verify-tc-before-record)

`processEmbeddedTC` (`internal/consensus/hotstuff/engine.go`, ~line 2047) calls `UpdateHighestTC` WITHOUT
verification when the TC does not advance the view (`targetView <= currentView`); only the advancing path runs
`verifySyncInfoTC`. `UpdateHighestTC` (`round_state.go`) keeps any TC with a higher view than the held one, so an
unverified TC can become the highest TC. It is then re-sent (Timeout/proposal `HighTC` fields) and persisted as
`EntryTC` (`engine.go` ~450, profile 1). No crash: `viewReportTCLocked` (`view_report_engine.go`) re-verifies the
TC and its HighQC before serving it in a view report.

State: in progress on branch fix/verify-tc-before-record (verify the TC before recording it).

## Unnamed one-off hotstuff package test failure (2026-12-09)

While developing branch fix/am42-signer-after-committee (commit 28029230), one plain
`go test ./internal/consensus/hotstuff/` run exited 1. The output was truncated, so the failing test is unknown.
It did not reproduce in 19 later runs with full output kept (5 on 28029230; 8 plain + 8 -race on ff0c4ceb, merged
as 6eeb8ae8; outputs in /data/blockchain/gov5-work/tmp/am42signer-loop-ff0c4ceb/).

Action on recurrence: keep the full output, name the test, and match it to this entry.

## Refused first start with N42_SEPARATE_VOTE_DB=1 leaves an unreferenced vote-store directory (2026-12-09)

On a first start with `N42_SEPARATE_VOTE_DB=1`, `Service.openVoteStore` (`internal/consensus/hotstuff/vote_store.go`)
creates the vote-store directory in its `mdbx.NewMDBX(...).Path(s.voteStorePath)...Open` call. Refusals come after
that: `profile1CheckStoredEpochs` (same function, the vote store and the chaindata records), and in `Service.Start`
(`service.go`) `recoverState` -> `recoverEpochState` (the profile-1 persisted-set check) and later start steps. The
chaindata marker (`voteStoreKey`) that references the store is written only after those steps, when the store is
seeded. `Start` closes the store on failure (`closeVoteStore`) but does not remove the directory. So a refused
first start leaves a vote-store directory that chaindata does not reference.

The next start WITHOUT the variable then refuses in `openVoteStore` (marker absent, store requested false, directory
present):

    independent vote store <path> exists but chaindata does not reference it: refusing to start without the journal (set N42_SEPARATE_VOTE_DB=1 to reconcile it, AM43 rule 5)

Pre-existing: the directory-before-checks order is older than the persisted-set check (5859e150), which only adds
one more refusal after the creation. Impact: the operator must remove the empty vote-store directory, or start again
with the variable set. Not reachable with the chain-94 launcher, which unsets the `N42_*` variables.

Suggested fix: create the store only after the checks pass, or remove a store created in this start when the start
fails (only if it was absent when `openVoteStore` began).

## CP1 next-block: bad-block mark after a failed start insert (2026-12-08, n42-52 review of 565b0d9e)

A node started from a bundle that carried `next-block.rlp` executes the stored block P+1 at start
(`snapshotjoin.InsertStoredNextBlock`, called from `Node.Start`). When that execution fails, the stored P+1 is
dropped (`DropStoredNextBlock`, `rawdb.DeleteNonCanonicalBlock`) so every peer path treats it as missing. Test:
`internal/snapshot_join_nextblock_badmark_test.go` `TestSnapshotJoinNextBlockExecutionFailureMark`. The body
cannot fail on its own (header P+1, certified by the anchor QC, binds it through checks (a), (b) and (d)), so the
test breaks the other input: it zeroes the sender's balance in the local plain state, and P+1's first
transaction fails with "insufficient funds".

What persists after the drop, as the code stands:

- `BlockChain.reportBlock` marks the hash bad, in memory (`badSiblings`) and on disk (`BadHeaderNumber`,
  written on its own goroutine). `DeleteNonCanonicalBlock` does not clear that table, so the mark survives the
  drop and a restart. A later successful import of the same hash does not clear it either.
- The start insert calls the chain directly, so the sync service's in-memory bad-block cache is not touched by it.

Effect: none on import. The mark is advisory for proposing only: `LowestSiblingAtHeight` skips the hash, and the
miner does not re-propose a deterministic rebuild equal to it. `InsertChain` does not consult it, so a peer's
valid copy of the SAME hash is accepted, not refused until restart. In the test, once the local state is
repaired, the peer copy executes to the source's result. (If the peer copy fails execution again, the sync
paths add the hash to their own in-memory bad-block cache, which lasts until restart; that is the existing
behaviour for any block.)

Does it matter: no. P+1 is certified by the anchor QC and bound to its header, so a failed execution means this
node's local state is wrong, not that the block is bad. The node cannot follow the chain from that state
anyway; the operator re-imports a bundle. The stale mark only stops this node proposing that exact hash at that
height, and the hash is already committed. Recorded, no change.

## AM42 consensus_msg sender: per-peer back-off (2026-12-08, fixed on feat/am42-sender-backoff)

Fixed. `Service.sendConsensusMsgDirect` now filters peers through `consensusMsgSendState`
(`consensus_msg_backoff.go`, own mutex, entries only for currently listed peers; a late outcome for a pruned
entry is dropped). A send that fails stream negotiation (the adapter wraps `multistream.ErrNotSupported` /
`ErrNoProtocols` with `hotstuff.ErrConsensusMsgUnsupported`; timeouts and cancelled contexts are not) marks the
peer unsupported for 4 min, then one probe follows (a second "na" re-marks it). The mark is cleared at once when
the transport's optional `ConsensusMsgSupported` (peerstore `SupportsProtocols`) reports the protocol, or when
the peer leaves the list. Three consecutive unanswered sends (timeout, reset, read failure) back the peer off
30 s, doubling per failed probe up to 4 min; only the probe's own outcome clears the probing flag or doubles the
period, and any answer byte resets the peer. Metrics: `hotstuff_consensus_msg_skipped_total{reason}`
(unsupported, backoff, probing) and `hotstuff_consensus_msg_send_failed_total{reason}` (unsupported, other).

Fixed in the same review: the pairing runs outside the engine mutex (C1); an rpc-delivered Timeout no longer
stops gossip forwarding (C2); the rpc path does not learn a validator to peer mapping (a replayed old Timeout
could remap it); the seen set prunes at most once per second.

## AM42 start announcement: two recorded gaps (2026-12-08, review of fix/p1-restart-reannounce-timeout)

A profile-1 member that restarts from its journal announces its start view once a consensus-topic peer is up
(`AnnounceStartView`, `Service.startAnnounceStartView`). Review found no safety problem. It recorded two
liveness/consistency gaps, accepted as they are:

- **The re-sent Timeout may differ from the pre-restart copy.** A view timed out before the restart is re-sent
  with the HighQC/HighTC held now, which can be newer than the copy sent before the crash. A Timeout's signature
  covers only its view (H2-v4 `base(identity, Timeout, view)`), so the two copies do not conflict. Collectors keep
  the first copy per sender, and nothing checks Timeouts for equivocation. A peer that kept the older copy uses
  its older HighQC, which costs views, never safety (E7a (b)).
- **Fixed (fix/p1-restart-leader-repropose): a leader that proposed before the restart did not re-send its
  proposal.** A restarted leader bound to a block `h` in its start view (journalled proposal, else seal
  reservation) now re-pushes `h` and re-proposes it through the normal propose path (same signature) when it
  holds `h` and `h` is still proposable; otherwise it sends Timeout(v) at once
  (`AnnounceStartViewWith`, `restart_repropose.go`). Only the binding the journal restored counts: a block
  this process proposes or reserves after the start is left to the propose path. A restored reservation for a
  later view also sends Timeout(v) at once. The caught-up report of a bound leader takes the same path, and
  whichever of the two runs first acts. Votes go only to the leader, and a peer that voted for `h` before the
  crash re-sends its vote only with its own Timeout, so the re-proposal mainly helps peers that missed it.

## Log events on HotStuff / profile 1 are announced at commit (2026-12-06)

Not a defect: the contract the log RPC keeps on HotStuff chains (profile 1
included), from `internal/commit_logs.go`.

- `eth_subscribe("logs")` and `eth_newFilter` + `eth_getFilterChanges`
  deliver a block's logs once, when the block is committed, on the leader
  and on followers alike, in ascending block order (a catch-up commit of N
  blocks is N events). A sealed or imported block that never commits is
  never announced; the leader's seal-time event is off on HotStuff.
- `removed: true` is never sent: a committed block is final.
- Delivery never slows commits. A commit only wakes one announcer
  goroutine (a coalescing one-slot signal); the announcer reads the durable
  committed head and walks the committed lineage down to the last block it
  announced, so commits racing on several goroutines are still announced
  strictly ascending, without duplicates or gaps, and a slow subscriber
  only delays announcements, which the next walk catches up. One walk
  announces at most the newest 4096 blocks; older ones are dropped with a
  Warn and counted in `chain_commit_logs_dropped_blocks`. A client that
  must not miss logs re-reads the range with `eth_getLogs`.
- Subscriptions do not survive a restart and nothing is replayed: a new
  subscriber sees blocks committed after it subscribed. The announcer
  starts after the start-up repairs (`BlockChain.Start`), so when the
  restart pulls the committed head back to the applied head, the blocks
  above it get their event when they are re-committed.
- Only blocks made canonical by `CommitToCanonicalWith` are announced.
  Replay-v2 output, what a snapshot import writes up to its pivot, and
  eth-el payloads written by the engine API (`engine_state_adapter.go`,
  `writeEnginePayloadBlock`) never produce log events; `eth_getLogs`
  serves them.
- A commit that rewrites the canonical chain announces the blocks of the
  new lineage that were not announced before (not only the committed
  block); a block already announced is never announced again, also when a
  canonical pull-back to the applied head re-commits it. The replaced
  blocks' logs are not retracted (no `removed: true`).

Open: blocks written by the replay-v2 engines (`internal/replay/
engine_v2_profile1.go`, `engine_v2.go`) store receipts without the log
index (`rawdb.WriteLogIndex`). An `eth_getLogs` range query with an address
or topic is answered from the index only, so it returns nothing for those
blocks; `blockHash` queries and criteria-free ranges still work. Done means
the replay writers index their receipts and existing replayed data is
re-indexed.

Mitigated by the log index coverage marker (`rawdb.ReadLogIndexedFrom`,
DatabaseInfo key `logIndexedFrom`): `eth_getLogs` serves blocks below the
marker (all blocks when it is absent) by the bloom-gated receipt scan, which
is bounded only by the RPC caps of 10000 blocks per query
(`maxFilterBlockRange`) and 10000 logs per result (`maxLogResults`), so
unindexed history is correct but slower than the index.

Writers of canonical blocks or receipts outside the live insert path, and
how each keeps the marker honest:

- replay-v2 (`internal/replay/engine_v2.go`, `engine_v2_profile1.go`):
  writes the index and sets the marker (branch
  `fix/replay-writes-log-index`).
- eth-el engine payloads (`writeEnginePayloadBlock`): store receipts
  through `rawdb.WriteReceiptsUnindexed`, which refuses receipts with logs
  for a block at or above the marker
  (`ErrUnindexedReceiptsInLogIndexCoverage`). eth-el datadirs never set the
  marker (only `writeBlockWithStateMode` does), so this only fires on a
  misused datadir.
- snapshot import (`internal/snapshotjoin`): refuses a datadir that holds
  block 1 (`requireFreshDatabase`), so no marker can exist, and writes no
  receipts.
- checkpoint (`internal/sync/checkpoint`), torrentsync
  (`internal/sync/torrentsync`), history backfill (`internal/sync/backfill`)
  and the eth-el downloader write blocks or canonical rows but no
  receipts: such a block has no logs on either `eth_getLogs` path, so
  nothing is missed.
- genesis (`genesis_block.go`, `fix_genesis_cmd.go`): block 0, no
  receipts.

A new non-live receipts writer must either write the index or call
`rawdb.WriteReceiptsUnindexed` / `rawdb.CheckUnindexedReceipts`.

## Client-paced event streams may skip blocks (2026-12-06)

Not a defect: the contract of the streams whose pace a client or a slow
consumer sets. Producers on the commit and build paths publish them with
`event.GlobalEvent.TrySend`, which never waits on a subscriber: when a
subscription channel is full its oldest queued event is replaced by the
new one. Intermediate blocks can therefore be skipped under coalescing,
and every skip is counted.

- minedBlock RPC subscription (`internal/api/mined_block_sub.go`,
  `pumpMinedBlocks`): MinedEntireEvent evictions are counted in
  `event_trysend_evicted_total{type="common.MinedEntireEvent"}`, the pump's
  own queue drops in `rpc_minedblock_dropped_total`, and a client 64
  notifications behind is disconnected (`rpc_minedblock_torn_down_total`).
- `MachineVerify` (`internal/api/agg_sign.go`): signs only the mined
  blocks it receives; evictions counted as above.
- newHeads (`ChainHighestBlock`) and the tx gossip announcements
  (`NewLocalTxsEvent`) coalesce the same way.

A client-paced stream cannot be lossless without letting the client stall
the node. A consumer that needs every block reads blocks by number
(`eth_getBlockByNumber`, `eth_getLogs` over the range).

## QMDB live-tree reload is O(history) (2026-09-06)

`ReloadForBuild` replays the entry log, so a node's start time grows with
the chain (rounds 32-35: 60-90 s at 13.8M blocks). Done means a checkpoint
the reload can start from.

## Intermittent startup stall after big-block legs (2026-09-06, rounds 32/34; 35g/35h)

A node logs "qmdb index loaded" and then nothing for 10+ minutes; the leg
loses that node past the 600 s readiness deadline and the next start of
the same store is fine. Rounds 35g (node3) and 35h (node2) added the
shape: the "index loaded" line reports a SHORT index (2,230,875 and
6,187,593 of 8,500,566 keys, puts == liveKeys), which the load prints
from its deferred summary on error as well as on success -- so the twig
scan most likely returned an error part way, `NewNode` returned it, and
the process exited (the pprof dump at +150 s is 0 bytes because the
server never came up). The stalled start's run.log was overwritten by the
next leg's start before it was read. debb97ef names the twig in the error
and logs it; the 35i runner copies run.log/run.err at +150 s and reports
whether the process is alive.

Round 35j named it: node2, `qmdb: load twig 64710 of 132328 (nextSlot
271007173, active 132327, indexed so far 6260263): qmdb: twig metadata
inconsistent (stored root does not match leafRoot+bits)`, logged at
01:32:51 and the process exited; the same store loaded all 132,328 twigs
at 01:42. A sealed twig in the middle of the store, read through one
read transaction, disagreed with its own metadata once and not the next
time -- a transient read, not the disk. 88b01d9e retries the startup load
three times on a fresh computer and read view. Still open: WHY a sealed
twig's stored root can disagree with its leaves on one read (a stale
leaf row from the evict/flush path? a value read past its transaction?),
and whether the same can happen on the live path.

Round 35l (node5, 03:35): all three attempts failed, at twigs 37904, 82102
and 85715 of 142788 -- a different sealed twig each time, so nothing on
disk is bad; the fourth start (the next leg, ten minutes later) loaded
all 8.6M keys. Ruled out since: the MDBX binding always opens with
NOTLS, so an unpinned read view is not it; the SIMD twig hasher
(`hashNodesRun`) has no shared mutable state; `recompute` is synchronous.
Still suspect: the leaf rehydration into the shared `scratch` buffer
(`LeavesInto` / `decodeSparseLeavesInto`) under a store whose leaf rows
were written by the evict/flush path -- the failures cluster at fleet
start, when seven nodes scan at once. Next: run the load under the race
detector against a copy of a failed store, or log the twig's leaf-row
length and the recomputed vs stored roots on the mismatch.

Round 35r (2026-09-07): the same mismatch on the LIVE path. The miner's
speculative reload (`ReloadForBuild`, the persistent per-leader
computer) failed four times across the fleet in one day -- node3 twice
within ten seconds of a mid-leg relaunch (pre-warm at 12:07:55, twig
169440; first build at 12:08:04, twig 20732), node5 and node6 once each
-- always a different twig, always transient. So the read is not only a
startup phenomenon, and "seven nodes scanning at once" is not required:
node3's two failures were one process reading alone. The consequence was
worse than a slow build: the build fell back to the default root, sealed
a stale block 19.7 s later, and its write panicked the miner worker for
the life of the process (fixed in 1f1140e3 -- a failed reload now
abandons the build, a stale seal is dropped before its write, and a
panic costs one block, not the worker). The mismatch itself stays open.

Round 35z2 (2026-09-08 05:15 EDT): node3's three startup attempts failed
on twigs 172644, 179292 and 185698 of 219511 (a different one each time,
all in the top quarter of the store), the process exited and the leg was
lost; the next leg's start loaded all 8,833,566 keys. Retries raised to
six, five seconds apart (n42-r35ac). Still open: the loader itself.

## Leader in-memory divergence after a branch switch (2026-09-06 round 32; cause found 2026-09-07 round 35m)

Round 32: node3 proposed a block with a root nobody could reproduce; a
restart healed it. Round 35m reproduced it with a leader tenure: a stale
seal, a branch switch to the lowest-hash sibling, then the leader's next
speculative build proposed with a wrong root (six rejections, zero
transactions). The builder's persistent speculative root computer
reloads trusting its index below a cursor for the store's layout, and an
unwind rewrites entries below that cursor. 359e1f89 voids the trust on
every unwind and failed-block revert. Round 35n B1 (node3, 13886258): the void fired ("branch
switch"), the next build rebuilt for 20 s, and the proposal was still
rejected -- so the fault is the unwind itself: a leader that had applied
its own losing sibling at 13886257, unwound to the parent, imported the
kept lowest-hash sibling and built on it has a state the six others do
not. The 20 s rebuild also times out the view (24 s views seen in the
decay), and with a tenure the same leader keeps re-proposing at the
height, so siblings recur. Then the probe: node3's persisted state at
the kept sibling 13886257 is byte-identical to node0's and node1's
(same head hash, same root, the tree reload matches) -- the unwind is
right on disk. The wrong root came from the speculative build's timing:
it waited for the parent to be PERSISTED (`WaitBlockPersisted`, header
present), and a sibling's header is stored on arrival, before its state
is applied; a build started in that window read the previous state, and
for an empty block the only difference is the winner's reward credit.
580d2f32 made the build wait for the applied marker
-- and round 35p showed that was wrong too: the wait runs BEFORE
`AlignAppliedBranch`, which is what unwinds a locally applied sibling
so the consensus parent can be imported, so a leader that had applied a
sibling failed every view of its tenure ("consensus parent not applied
in time", three timeouts a tenure). Reverted (persisted wait + align,
the original order). The void on branch switch was removed too
(99ea54ad): its 10-23 s rebuild timed out views under plain rotation.

What is left, then, for the bad root after a switch: the persisted
state is right and the speculative computer rebuilt from it was still
wrong, and the only accounts that differed in those zero-transaction
blocks are the ones the losing and winning siblings both credit (the
coinbase and the dev faucet). The builder reads accounts through the
LIVE tree (`QMDBLatestAccountSource` -> `Lookup`), so the suspect is the
live tree's in-memory state after RevertBlock + the winner's apply (the
index or the live bits for those two keys), not the disk. A reload of
the live tree from disk after a mutating unwind would test it, but that
reload is O(history) (60-90 s here). Until then: tenure 1 (rotation has
run whole rounds clean); with tenure the sibling race after a stale
seal recurs and the leader that switched builds the bad block.

Resolved 2026-09-08 (2685afb5): the miner's persistent speculative
computer now receives every undo record the live tree's branch switch
applies and peels them on its next build, lowering its trust cursor to the
unwound block's first slot, so the reload rescans exactly the rewritten
slots. Round 35z reproduced the failure in an empty-block decay (BAD BLOCK
13964698 after a sibling switch at 13964697, all six followers agreeing
against the leader); 35z2 is the first round on the fix. Leave this entry
until a full tenure round completes without a BAD BLOCK.

Not resolved. 35z2 B1 (05:46 EDT) reproduced it WITH the miner rewind in
place and with three distinct roots for the empty block 13966002: the
miner's speculative tree (55c1, built after the rewind + incremental
reload), the leader's live tree (d866: the leader had applied 019b,
unwound it to build its own candidate, then converged back to 019b and
re-applied it), and all six followers (95f0: applied the sibling 1c89,
unwound it, applied 019b). A lib/qmdb round trip of both shapes passes,
so the difference is above the tree (QMDBRootComputer.RevertBlock and
its staged-flush / reclaim state, the re-import path after "converging
on lowest-hash sibling", or the miner's incremental reload after a
rewind). What always precedes it is a sibling storm caused by the
startup: the miner pre-warm held minerRCMu for ~3.5 min after HotStuff
started, so 11 views timed out and their stale candidates surfaced at
one height (bcadd720 makes the pre-warm synchronous). Next: instrument
the live tree root after every apply/unwind on all nodes, and reproduce
the exact 35z2 sequence in a test at the BlockChain level.

35z5 (2026-09-08 13:32 EDT) narrows it to the STARTUP revert and clears the
tree layer. The fleet started on a chain whose last blocks came from the
sweep fleet, stopped without draining its head. node3 came up with its live
tree at slot 489598909 against the other six at 489543974, logged "startup:
reverting speculative (uncommitted) blocks to last committed head" plus a
depth-1 branch switch, pre-warmed its miner tree from the repaired store
(489543974, matching), became leader for the next view and sealed 13978490
with root 06f305d9; all six followers computed 7b25df27. No view timed out
first and no sibling storm preceded it -- the pre-warm fix held -- so the
trigger is the startup revert alone. lib/qmdb reproduces none of it:
revert_reapply_test.go now covers revert-then-reapply, sibling-revert-then-
winner, and the startup shape (load a store that HAS the block, revert with
the persisted undo record through a marshal round trip, then reload the
repaired store into a third tree and seal the next block on it) -- all three
agree with a tree that never saw the block. So the divergence is above the
tree: the node's revert path (unwindForReimport per block, PlainState
alignment, the applied marker) or what the leader executes on top of it.
Next: log the live tree root and applied marker on every node after startup
repair, and have the leader refuse to build until its applied head equals its
committed head.

**2026-09-09, round 35za: the startup revert is NOT the cause.** The
fingerprint that 60233433 added answered the question it was built for. All
seven nodes came up on `root 4dac01037782e8a1 nextSlot 520655309 applied
13994588 head 13994588` -- identical, no node holding an uncommitted block.
Two blocks later 13994590 came out with THREE roots: the proposer's miner
tree sealed `d37eafb0`, the proposer's own live tree computed `4c7768f4`
("live QMDB tree root does not reproduce sealed root"), and all six
followers computed `e2a77c89`. The six agree, so the proposer is wrong on
both of its trees, and it was wrong before it built: its live tree had
already diverged while importing 13994589, the block it had itself sealed
in the previous leg and re-imported after the restart.

So the shape is: a node that sealed a block, restarted before it was
committed, and then re-imported its own block, ends up with a live tree that
differs from the nodes that only ever imported it -- while every startup
fingerprint says the state was identical. Whatever differs is not the root,
the append cursor, the applied marker, or (checked in the test below) the
index.

`lib/qmdb/revert_reapply_test.go` holds the closest handle: revert-then-
reapply, sibling-revert-then-winner, and the startup shape (load a store that
HAS the block, revert with the persisted undo record, reload the repaired
store into a third tree). The first two pass. The third FAILS -- but not
reproducibly: in isolation the same revert-then-apply produces the fleet's
root, and the failure appears only with a miner-tree load and index audits
between the revert and the apply, with a different wrong root as those
statements change. It is skipped unless `N42_QMDB_REVERT_INVESTIGATION=1`.
The next step is to bisect the statements between the revert and the apply --
that instability is itself the signal, and it points at state shared or
carried across two Tree instances in one process, which is exactly what a
node has (the live tree and the miner's speculative tree).

## Plain `Account` table frozen at 13,750,514 on the qs fleet (2026-09-06, round 26)

`N42_STATE_WRITE_QMDB_ONLY=1` stopped plain Account writes; QMDBMeta records
`accountFrozenAt`. Every later start of those datadirs needs
`N42_STATE_READ_QMDB=1`, or the miner, txpool and RPC read stale accounts.
No repair tool rebuilds the table from the tree yet.
A Profile-1 start refuses a datadir with the marker, whatever the environment
(`checkProfile1AccountTable`); other chains start as before.

## Root divergence on the first block after a restart -- mechanism found (2026-09-10)

Round 35zg B1: the leg's restart reverted the incoming leader (node6) to the
committed head 14029922 while consensus named 14029923, applied before the
stop, as the parent. `commitWork`'s align is a no-op when the applied head is
below the parent, so the speculative build of 14029924 ran on a miner tree
reloaded at 14029922, the parent was re-imported a second later, and the
parked task was proposed because the speculative-hit check compares only the
parent hash. Three roots for an empty block: proposer c6901af1, proposer's
live tree 921cf405, followers c63d8299. Guarded from n42-r41 on (a build
whose parent is not the applied head is abandoned or imports the parent
first); the two-tree design that makes the mistake possible is track 3b of
QS_REPLAN_2026-09-09.md.

## Sequential fallback dropped delta credits -- FIXED (2026-09-20, round 35zzx)

Round 35zzx died on a BAD BLOCK at 13659302: the leader (node0) computed
root b552d4, all six followers computed bfcb7f, and the leader then sealed
13659303 carrying b552d4, so every follower rejected it ("deferred
execution: header 13659303 carries parent state root ..., this node
executed ...").

The finalize traces agreed on everything that was easy to compare: 23000
transactions, 20154 dirty accounts, identical coinbase and faucet balances,
and 20151 accounts written on both sides. The one difference was the second
counter, which `IntraBlockState.DirtySetSizes` returns under the name
`dirtySlots` but has been repurposed to count dirty accounts that are EMPTY
(nonce 0, balance 0 -- the EIP-161 deletes): 17037 on the leader against 1
on the followers. 17037 is not 2x8191; EIP-2935 writes exactly one slot per
block (`vm.StoreParentBlockHash`), which is the followers' 1.

So the leader ended the block with 17,036 accounts emptied. The money had
left the senders on both sides -- the faucet balance matched to the wei --
and on the leader it never arrived.

Cause: the leader's build was the only one in the round to fall back. Its
`parallel block` line reads `fallback=true, aborts=9064, executions=41263`;
the followers imported the same block with `fallback=false`. A recipient the
block only credits is recorded as a DELTA write (`RecordDeltaWrite`), whose
`Value` is nil and whose `Delta` carries the increment. `executeParallel`
replays those through `MVS.WriteDelta`; `runSequential` replayed every write
through `MVS.Write`, where a nil value means DELETED. `applyMVSToIBS` then
saw `value == nil && delta == nil`, put the address in `deletedAccounts` and
called `ibs.Selfdestruct` on it. Every credit-only recipient in the block was
selfdestructed.

Fixed in internal/parallel/executor.go: `runSequential` now mirrors the
parallel write-back. Regression: `TestSequentialPathKeepsDeltaWrites`
(internal/parallel/sequential_delta_test.go) covers both sequential entries
-- the `numTxs <= 2` shortcut inside `Run` and the wave-limit fallback -- and
fails on the old code with "recipient folded as value=[] delta=nil".

Note the blast radius: any block with 3+ transactions that exhausted
MaxWaves, and EVERY block of 1-2 transactions, lost its credit-only
recipients. Small blocks on the fleet are the empty ones (3 dirty accounts,
no transfers), which is why this surfaced as one bad block rather than a
constant drift. Evidence preserved in /data/blockchain/divergence-13659302/
(node0-leader, node1-follower).

Still open, separately: why that build fell back at all. 9064 aborts on
23000 transactions is the wave limit doing real work, and a fallback on the
leader's critical path also costs the block its parallelism.

## A quorum-committed block that no node stored -- fix CONFIRMED in a fleet round (2026-09-21, round 35zzzg -> 35zzzi, S23b/S26)

**STATUS (S26, 2026-09-21): fix prepared, not yet launched.** Root cause per
PART 1 of S26's own investigation (docs/QS_BLOCK_TIME_BUDGET.md 6cz):
under two-phase (deferred-execution) voting, `processProposal`'s Round 1
branch voted immediately, checking the extends-rule (`extendsJustify`)
only when the block happened to already be locally imported -- which is
essentially never true the instant a Proposal arrives, so the check was
skipped on the ordinary path, not just a rare race. Round 2
(`processPrepareQC`) had no extends check at all. Fix (no switch --
safety is not optional): both rounds now refuse a vote for a proposal
that does not extend its own JustifyQC block, once the block's real
parent is known (via the existing checked/imported bookkeeping; no wire
change). Leader side: `recordSealedOnParent` (the height-level
single-candidate guard) now runs at seal time, before push/propose,
instead of after the write completes, closing the window a second,
independently-sealed candidate on the same parent could slip through
while the first one's write was still in flight. Regression tests
`TestTwoPhasePrepareVoteRefusesNonExtendingProposal` and
`TestTwoPhaseCommitVoteRefusesNonExtendingProposal`
(internal/consensus/hotstuff/conflicting_commit_test.go) fail on
n42-r92's source and pass with the fix. Code commit `e49ce151`
("fix(hotstuff): refuse to vote for a block that does not extend the
committed head; drop stale seals before proposing"). Build: n42-r94 =
n42-r92's exact file set + this fix. Prepared round: 35zzzi
(run-r35zzzi.sh/chain-35zzzi.sh), with two new harness safety checks
(conflicting commits per height; a leg bench-run.sh itself refused to
measure), tested offline against 35zzzg (flags) and 35zzzf (clean).
Launch is the commander's call.

**STATUS (S31, 2026-09-21): refinement prepared, not yet launched.**
Round 35zzzi (6dg) confirmed the S26 fix holds in a full fleet round (0
conflicting heights across 3,355 checked) and measured its real cost
(Round1 60-72 -> 153-262ms; CommitQC(v) later than the leader's own
build end in 33% of win1 views, 78-83% of win2 views). S31 recovers the
cost without touching the rule: `extendsJustify` only ever reads a
block's parent hash, a header field never touched by
`CheckDeferredBlock`'s per-transaction check, so the two-phase Round 1
prepare vote now fires on a new `EventBlockHeaderKnown` (emitted by the
block-push path as soon as the header is peeked, before the full body
decode) instead of waiting for the deferred check. Round 2 is
unchanged; no header event falls back to the existing checked/imported
gate. Code commit `c124146e` ("perf(hotstuff): decide the prepare vote
on the block header, not the deferred check"). Full PART 0 proof (same
predicate as S26, timing only) and the binding argument (hashing the
header alone suffices) in docs/QS_BLOCK_TIME_BUDGET.md 6dh. Build:
n42-r95 = n42-r94's exact file set + this change. Prepared round:
35zzzk. Launch is the commander's call.

**SEVERITY (commander, 2026-09-21, from node5's raw log): this is a consensus SAFETY violation, not only
a liveness halt.** Both blocks were COMMITTED, one second apart, by honest nodes: `block committed!`
view 8784 hash `7a6d85...23259c` at 15:05:56 (votes 5/5 in both rounds) and `block committed!` view 8785
hash `f47f65...13d8ac` at 15:05:57 (votes 5/5 in both rounds) -- two different blocks at height 13661138
with the same parent (13661137, `5f35affe...`). The state did not fork only because no node could import
the second one; the chain halted instead. Two defects are needed for this and both are on the main line:
(1) the leader proposed, in view 8785, a block sealed on a parent that its own view-8784 block had
already superseded (a stale speculative build was pushed and proposed; the only check that caught it ran
at WRITE time, after the proposal had gathered its CommitQC -- `PROPOSE_BEFORE_WRITE`); (2) six followers
cast prepare AND commit votes for a block that does not extend the block they had just committed: the
deferred-vote path (`deferred check: block passes, vote may proceed before its import`) and the
extends-check that fails open (6ce: proposal.go, prepare 'gated on nothing beyond the Proposal message
itself') let a conflicting sibling through. A correct vote rule alone would have made (1) harmless.
Required before any further protocol-path change is adopted: a regression test that replays exactly this
(commit X at height h in view v; proposal Y at height h with X's parent in view v+1 -> no vote), and the
vote rule fixed to refuse it. Tracked as QS queue step S26.

Round 35zzzg, leg B2 (`N42_LEADER_WRITE_ASYNC=1`), 15:05:56-57 EDT, views
8784-8785. Node5 led a 4-view tenure (8782-8785) into which the last two
views both produced a block claiming **height 13661138**: view 8784
sealed and successfully wrote hash `7a6d85…23259c` (parent `13661137`);
a SECOND, separately-sealed candidate for the same height, hash
`f47f65…13d8ac` (`0xf47f6514cc`, parent `5f35af…3e51ab` = block
13661137's own hash -- i.e. also a direct child of 13661137, a genuine
sibling of `7a6d85…`), was independently pushed, proposed under view
8785, and **collected a full 5/5-vote CommitQC**. By the time node5's
own write of `f47f65…` ran, its local applied head had already advanced
to `7a6d85…` (13661138) via the OTHER candidate's earlier write, so the
authoritative write-path check (`checkQMDBLeaderSealParent`, unrelated
to and NOT bypassed by S23's relaxed pre-check) correctly rejected it:
`ErrStaleSeal`, `"sealed block is stale (applied head moved past its
parent)"`. Every one of the other six nodes received `f47f65…` via
direct push, cast a deferred (import-pending) vote for it
(`"deferred check: block passes, vote may proceed before its import",
number: 13661138`), then -- finding their own local head ALREADY at
`7a6d85…`/13661138 by the time `f47f65…` needed a home -- filed it as
`"add future block"` rather than importing it, since its parent slot
was already occupied by the sibling they had already applied. All seven
nodes then commit the QC (`"received Decide, committing block"`) but
can never execute it (`"hotstuff: committed block not executed
locally"`, `failures` climbing 1/2/3...), and `fetch-on-miss` retries
forever against peers that also only have the sibling. **A block with a
full, valid CommitQC exists in zero of the seven nodes' chains.**

Evidence: `/data/blockchain/wr-logs/r35zzzg-keep/node{0-6}-B.log`,
15:05:55-15:06:03 and again at restart 15:07:2x-15:19:3x (`"hotstuff:
persisted committed QC names a block this node does not have"`,
identical on all 7 nodes). Key lines (node5, chronological): `"hotstuff:
sealed block dropped — phase left WaitingForProposal" {block:
0x99e7eeba5f, view: 8785}` (a THIRD, later candidate for the same
tenure, correctly discarded by the engine's own phase check -- not
implicated further); `"🔨 Successfully sealed new block" {hash:
7a6d85…23259c, number: 13661138}`; `"hotstuff view timing: view=8785
role=leader ... votes=5/5"`; `"propose-before-write: the write failed
AFTER the Proposal left" {err: "sealed block 13661138 parent
5f35affe70bce8ac is no longer the applied head (13661138/
7a6d850bacab3b27)...", hash: 0xf47f6514cc}`. Follower lines (all six,
identical shape): `"block push: arrived"`, `"deferred check: block
passes, vote may proceed before its import"`, `"add future block"
{hash: f47f65…13d8ac, number: 13661138}`, `"received Decide, committing
block"`, `"hotstuff: committed block not executed locally"`.

Classification: **(B) -- reachable on r92 too, an open consensus-
liveness issue for the main line, not specific to S23's relaxed
pre-check.** The rejection that actually discarded the block ran
through `checkQMDBLeaderSealParent` under `bc.lock`, the ORIGINAL,
unrelaxed authoritative check -- S23's own bypass (`checkSealParentApplied`
accepting `asyncWriter.ExpectedParent()`) governs a different, earlier
gate and, even if it had taken the non-bypassed branch instead, the
same race (two views deciding two different blocks for the same
height) would have produced the same outcome. The actual bug is
upstream of the write path entirely: under fast, sub-second view churn
at a leg's teardown (views 8784/8785/8786 landing within ~7 seconds,
against this whole campaign's usual 650-900 ms full-block cycle),
`PUSH_BEFORE_WRITE`/`PROPOSE_BEFORE_WRITE` plus deferred (import-
pending) voting let TWO views' worth of proposals from the SAME
tenure-holding leader both collect quorum votes for the SAME height,
and nothing in the commit/import path reorgs a later-decided QC over an
already-applied sibling -- it just parks the QC'd block as unreachable
forever. Retiring `N42_LEADER_WRITE_ASYNC` (the commander's ruling on
S23) does NOT close this hazard.

Why it matters: a committed-but-unstored block halts the chain
permanently on restart -- the next leg (A2) inherited a parent it could
never fetch from anywhere and produced zero blocks for its entire
20-minute run, yet the harness's own run script printed `ROUND DONE`
over it (the analysis-side refusal, `"chain is not producing"` in
`bench-run.sh`, does not propagate to the runner's own terminal status
line). Undetected, this looks like an ordinary round completion in any
log grep that only checks for `ROUND DONE`.

What would detect it early: a harness check that every leg's decay
phase actually produces empty blocks (it already computes this --
`"decay done: N empty blocks produced"`, N=0 here -- the number already
exists in the log) and marks the ROUND `ABORTED` rather than `DONE`
when any leg reports 0. No fix to the consensus/import path is proposed
here.

**Retroactive fleet-wide check (S25 Job 4, 2026-09-21).** The harness's new
per-height, at-most-one-distinct-hash check was applied offline to every
kept round from today: `r35zzy`, `r35zzz`, `r35zzza`, `r35zzzb`, `r35zzzc`,
`r35zzzd`, `r35zzze`, `r35zzzf`, `r35zzzg`, `r35zzzh` --
`wt-r27/scripts/qs-analysis/height_conflict_check.py`, joining each
round's `"hotstuff: block committed"`/`"block committed!"` lines (hash +
view, no height) to a height via a hash-prefix table built from
`"block push: received"`/`"🔨 Successfully sealed new block"`/`"add future
block"` lines (all three carry both hash and height; the join key is the
first 6 hex characters of the hash, since different call sites truncate
hashes differently but always from the same prefix). **48,809 committed
heights checked fleet-wide across the 9 non-conflicting rounds plus
35zzzg; the ONLY conflict found anywhere is 35zzzg's own height
13661138** (hashes `7a6d85`/`f47f65`, views 8784/8785, exactly as
already documented above) -- zero conflicts in the other 9 rounds
(4,317-6,376 heights checked per round, 0 unresolved hash-to-height
joins in 9 of 10 rounds, 8 unresolved in 35zzzg from short-lived A2
retry noise, none affecting the conflict count). This is not proof the
defect is rare in general -- it is one incident in ten rounds' worth of
logs, at a leg-teardown timing this campaign has otherwise only produced
once -- but it is the full extent of what today's evidence shows: no
other kept round shows a second committed hash at any height.

**Confirmation round (S26, 2026-09-21, round 35zzzi, n42-r94 = n42-r92 +
`e49ce1512ff3cf17d5200d96b16fe191b4b8b09d`).** Full two-leg fleet round,
`GOMEMLIMIT=10GiB` throughout, docs/QS_BLOCK_TIME_BUDGET.md 6dg:
`height_conflict_check.py` re-run independently of the harness's own new
check finds **0 conflicting heights across 3,355 committed heights** --
matching the harness's own result. The fix's one new log line
(`"commit vote REFUSED: proposal does not extend its JustifyQC block"`,
`processPrepareQC`'s Round 2 guard) fired **0 times on any of the 7
nodes** -- the stale-sibling race did not recur this round. The fix's
OWN new leader-side guard (`"miner: suppressing divergent same-height
sibling"`, moved to run before push/propose per the fix) fired **exactly
once** (node6) -- the one genuine same-height-sibling collision this
round produced, caught before either candidate was ever proposed,
demonstrating the fix's own mechanism working as designed, not merely
absent because the race never recurred. The much larger, unrelated
`"sealed block is stale"`/`ErrStaleSeal` count (365-378 per node,
identical on every node) is the ordinary, pre-existing background rate
of a speculative build outracing real chain progress -- confirmed
harmless by the same 0-refusal count (none of these stale-seal events
was preceded by a proposal that had also collected votes). **The fix's
cost is real, not free**: Round1 rose from this lineage's own ~60-72 ms
baseline (n42-r92, round 35zzzf) to 153-262 ms, close to the ~180 ms the
fix's own design predicted (Round1 now waits on `CheckDeferredBlock`);
`CommitQC(v)` becomes the LATER event than the leader's own speculative
build (the vote round back on the critical path) in 78-83% of the
round's own second-window views, versus only 33% in the first window --
a real, measured throughput cost, concentrated in the leg's already-slow
second window, that should be tracked rather than assumed zero in future
comparisons against pre-S26 rounds. **Status: fix confirmed safe and
adopted; n42-r94 is the base binary from here forward regardless of the
measured cost, which is a tracked, not blocking, item.**

**2026-09-21, round 35zzzk (n42-r95, S31): 35 `import-gated vote REFUSED`
lines, all one incident (view 6557, all 7 nodes) -- an already-committed
block's own hash (view 6556) resurfaced one view later carrying a
self-referential JustifyQC (`justifyBlock == blockHash`); `extendsJustify`
correctly refused it, the view timed out and formed a TC (~5-6s, one view
only), 0 conflicting heights held. The refusal is correct, not a bug; the
upstream mechanism that let an already-committed hash resurface with a
self-referential justify one view later -- present in r95, not observed
in r94 -- is untraced and open (docs/QS_BLOCK_TIME_BUDGET.md 6dj).

**2026-09-23, S34: mechanism found, fix PREPARED, not yet launched.**
`internal/miner/worker.go`'s sibling-suppression path re-proposes the
FIRST block ever sealed on a parent without checking whether that
height has since been committed and written; in the incident, a
leftover seal-completion event re-injected node1's own ALREADY-
COMMITTED block (`a990bc..`) as a fresh candidate via `NotifyBlockSealed`
-> `onBlockReady`, which builds `Proposal.JustifyQC` from the leader's
own highest-known QC unconditionally -- the one guard that could have
caught the mismatch (`importedParents[blockHash]`-gated) fails open
because `importedParents` is populated only by `internal/sync`'s
import-notification call sites, never by a leader's own local write
path. The genuinely correct next block, already sealed and waiting,
was then ALSO silently dropped by the unrelated
"phase left WaitingForProposal" guard, because the stale proposal had
already advanced the view's phase before being refused by the voters.
Fix: `onBlockReady` now refuses UNCONDITIONALLY to propose a block
equal to its own JustifyQC.BlockHash, placed before any phase
mutation so a rejected stale proposal leaves the phase open for a
genuinely fresh seal to still succeed; `worker.go`'s sibling-suppression
path also checks the chain's own current head before re-proposing
(best-effort, not the safety net). Code commit `7288c8f0` ("fix(miner):
never re-propose a committed or already-proposed block; keep the fresh
seal"). Tests: `TestSealedBlockDroppedWhenItWouldJustifyItself`,
`TestFreshSealStillProposedAfterAStaleSelfJustifyAttempt` (the exact
incident end to end), `TestSealedBlockProposedWhenNotSelfJustify`
(`internal/consensus/hotstuff/proposal_self_justify_test.go`), all pass
including under `-race`; existing S26 regression tests unaffected. Full
mechanism/fix/timeline writeup: docs/QS_BLOCK_TIME_BUDGET.md 6dp;
docs/QS_HANDOVER_20260920.md "S34" section. Build: n42-r97 = n42-r96's
exact file set + this fix. Prepared round: 35zzzm (single configuration,
no A/B), queued behind 35zzzn. Launch is the commander's call.

**2026-09-23, round 35zzzm: fix CONFIRMED.** Guard fired 0 times (the exact incident did not recur this round); 0 `import-gated vote REFUSED`; 1 `sealed block dropped -- phase left WaitingForProposal` (vs 35zzzn's baseline 2), at 20:32:56, 6s into the round's own external memory-abort sequence and with 0 sibling-suppression lines preceding it -- classified as a shutdown artifact, not a sibling-suppression drop. 0/9,089 conflicting heights. Round ABORTED at 20:33:13 on an external memory spike (a foreign Rust/C++ coverage build's `cc1plus`, not the qs fleet -- see docs/QS_BLOCK_TIME_BUDGET.md 6dt), after both B1 and B2 had already completed their own win1/win2 measurement windows. **Status: n42-r97 adopted as the fleet base.**

## A follower re-decodes ~160k already-pool-resident transactions on every pushed block -- fix PREPARED, not yet launched (2026-09-22, S32)

**STATUS (S32, 2026-09-22): reuse fix prepared, not yet launched.**
6df/6di found a follower's block-push receive path
(`blockPushStreamHandler` -> `decodeChunkedBlock`) RLP-decodes every
transaction of a pushed block even though ~99.4% of them already sit
in the pool, decoded, with sender cached (the fleet's own measured
shape) -- 2.93 KB of the node's own 11.5 KB/transfer allocation.
`common/block/block_decode_reuse.go` (new) computes each transaction's
hash from its own raw RLP slice in the block body -- verified the
exact canonical hash preimage for all five transaction types
(docs/QS_BLOCK_TIME_BUDGET.md 6dk PART 0/1a) -- and asks the pool
before decoding, reusing the object on a hit for Legacy/AccessList/
DynamicFee only (Blob/SetCode always decode fresh, matching the
existing `hashFromEncoding()` cache-provenance boundary). Behind
`N42_BLOCK_DECODE_REUSE_POOL` (unset/"0" = today's decode exactly).
Offline proof (`BenchmarkDecodePushedBlock`, 160,000-tx block): B/op
falls 94.4% at the fleet's own 99.4% hit rate (130.8 -> 7.36 MB), ns/op
falls 47% (29.9 -> 15.8 ms) -- well past the task's own 40%-B/op /
no-regression bar. Code commit `f961f63e` ("perf(sync): reuse
pool-resident transactions when decoding a pushed block"). Full PART
0-4 writeup and prediction 95 in docs/QS_BLOCK_TIME_BUDGET.md 6dk;
mutability/aliasing findings in docs/QS_HANDOVER_20260920.md's own
"S32 PART 1" section. Build: n42-r96 = n42-r95's exact file set + this
change. Prepared round: 35zzzl (run-r35zzzl.sh/chain-35zzzl.sh), A/B
by leg on the new switch, GOMEMLIMIT fixed 10GiB every leg. Launch is
the commander's call.

**UPDATE (2026-09-22, S32 analysis): round 35zzzl ran; reuse measured
0% on every node in both switch-on legs (dec=full on every full
block, fleet-wide, no exceptions) -- prediction 95 is UNTESTED, not
falsified. Root cause is not the patch (every code path -- env parse,
`WithTxPool` gating, the PeekHeader wiring, the hash preimage, the
eligibility list -- re-checked correct against the live wiring): the
fleet's tx-gossip publish side has relayed zero messages fleet-wide
(the `"tx gossip: receiving"` canary never fires) since
`N42_TXPOOL_NOLOCALS=1` entered the baseline at round 35z3/35z4
(2026-09-08), because `NewLocalTxsEvent` -- the only event
`broadcastTxs` republishes -- is never sent for a `local=false`
(NOLOCALS-forced) submission; combined with `-shard-senders` routing
each sender to exactly one node's own RPC/pool, a follower's pool
structurally never holds another node's share of a block's
transactions. This has been true for every round run under this
baseline, not just this one. Full trace in
docs/QS_BLOCK_TIME_BUDGET.md 6dl. Safety stayed clean (0/4,495
conflicting heights, no BAD BLOCK, 0 refusals); n42-r96 is recommended
as the fleet base for S31's header-vote fix, with the reuse feature
left dormant (default off) pending either a propagation fix or a
re-scoped prediction.**

## Node shutdown closes the DB while an import is in flight -- logs a BAD BLOCK (2026-09-25, S46, round 35zzzx)

The campaign's first BAD BLOCK: block 13663008 arrived via push at the
same second the harness's own end-of-round SIGTERM began tearing the
node down; the import raced an already-closing MDBX handle
(`ProcessParallel: prefetch pending credits: ... db closed`),
"context canceled" fleet-wide for the same block on every node that
touched it. All seven nodes' own last successfully-committed block
(13663007) is identical; `height_conflict_check.py` found 0
conflicting heights. Not a validation defect and not related to the
round's own pool-overflow pacing question -- 13663008 was never
voted on or committed anywhere. Full trace: docs/QS_BLOCK_TIME_BUDGET.md
6e8. **The harness's end-of-round check should ignore BAD BLOCK lines
that occur after a leg's own SIGTERM, so a shutdown race does not
read as a live-round safety failure.**

## Gossip relay of pool-refused transactions -- accepted known gap (2026-12-06, mx7702)

gov5's transaction gossip validator is a no-op: it relays every
transaction, and the pool refuses afterwards. A transaction the pool
refuses at admission (for any reason, including the Profile-1 rule
"self-sponsored authorization is not includable on Profile 1") is
therefore still relayed to peers. Every receiving pool refuses it in
turn, and gossip de-duplication bounds the spread. P1_INCLUDABILITY
round 6 (rs docs/p1-admission-self-sponsored 0171fe83e, section 5.1
item 1) says a client SHOULD NOT relay such a transaction and records
this gov5 behaviour as an accepted exception (n42-b2, 2026-12-06).
**Open: close it for all refusal reasons together, by running the
pool's stateless admission checks (sender recovery included) in the
gossip validator.**

## SetCode (type-4) transactions and the pool journal -- FIXED in a60ab6fa (2026-12-06)

**Status at the pin a60ab6fa: fixed.**
- 94989e1f (merged in 0f3093b4) adds the SetCode case to the protobuf decode,
  authorization list included.
- 4adec1b2 tests the pool journal round trip and the Profile-1 reload of
  SetCode transactions.
- a5c3af73 makes Marshal return the SetCode canonical-encoding error instead
  of writing a bad entry.

A pooled type-4 now survives a restart. The proto decode is a stopgap until
the journal stores canonical EIP-2718 bytes (see "Frozen-body codec" below).
The text below is the original finding.


`transaction.Marshal` writes a type-4 transaction, but the protobuf
decode switch (common/transaction/transaction.go, `default:` arm) has
no SetCodeTx case and fails with `unsupported transaction type: 4`.
The pool's persisted-transaction reload counts such an entry as
unreadable and drops it ("Dropped unreadable persisted tx journal
entries"), so a pooled type-4 does not survive a restart. Found while
writing the Profile-1 self-sponsored admission tests, which therefore
cover the reload path only through AddRemotes (the same addTxs path).
~~Open: add the SetCodeTx proto decode (authorization list included)
and a journal round-trip test.~~ Done; see the status above.

## eth_sendTransaction with an authorizationList is not tested end to end (2026-12-06)

Since 6b8c72e7, `TransactionArgs.toTransaction` builds a SetCodeTx when
`authorizationList` is present; only that conversion is unit-tested.
Signing it through the keystore and submitting it is not. The path is
`SendTransaction` -> `SubmitTransaction` -> `TxsPool().AddLocal` ->
`validateTx`, the same admission as `eth_sendRawTransaction`, so the
Profile-1 self-sponsored refusal applies to it too.
**Open: an API test that signs a type-4 via eth_sendTransaction and
checks it is pooled, and refused when self-sponsored on Profile 1.**

## No end-to-end test of the serial fallback after ErrParallelNotApplicable (2026-12-06)

aba1da08 makes fillTransactions rebuild the serial heap from an
untouched copy of the pending map (clonePendingMap) after BuildParallel
returns ErrParallelNotApplicable; before, it rebuilt from the map the
first heap build and the parallel pick had already consumed, losing
each account's head transaction (and every one the pick had taken) from
that block. Only the helper is tested (TestClonePendingMapSurvivesHeapBuild).
Scope: pre-Glamsterdam blocks with N42_MINER_PARALLEL_FILL on.
**Open: a fillTransactions test that forces ErrParallelNotApplicable
and asserts the serial fallback includes every account's head.**

## Frozen-body codec still stores uncovered tx types as protobuf -- fix PARKED (2026-12-06)

common/block/body_compact.go stores transaction types the compact codec
does not cover (blob, SetCode, post-quantum) with tx.Marshal (protobuf).
Since 0f3093b4 a SetCode tx survives that path (its EIP-2718 encoding is
carried in the proto `sign` field), but the clean form is to store
EIP-2718 bytes there, as rawdb's encodeTxForStorage does for the hot
table. That change is ready on branch parked/frozen-body-eip2718
(a9dc551a fix, 062a60d8 test; full log EXIT 0) and is NOT merged
(n42-b2, 2026-12-06): it is a one-way storage format change (an older
gov5 cannot read a new frozen body holding a blob or SetCode tx) with no
user on Profile 1, where the freezer is refused at start-up (cb316984).
**Open: merge it when a non-Profile-1 chain needs the freezer with
these tx types.**

Related remaining gap: `Transaction.ToProtoMessage` cannot return an
error (fixed interface, used by Body.ToProtoMessage), so a SetCode tx
whose canonical encoding failed would yield an empty `sign` there.
Marshal and MarshalV2 return the error (fix/setcode-marshal-encode-error).
A signed SetCode tx cannot fail to encode for any value the type holds.

## Round-7 code eviction: lag walk and full-sweep fallback untested (2026-12-06)

e469572d evicts pooled txs of senders that gained code (P1_INCLUDABILITY
round 7). Tested: a SetCode in the new head's body, and the first-reset
full sweep. **Open: tests for the 2-4 block lag walk (authorities read
from intermediate bodies) and for the full-sweep fallback (lag above 4,
non-linear reorg, missing parent).**

## hash.DeriveShaETH does not match a reference ordered trie

`hash.DeriveShaETH` (common/hash/mpt_trie.go:25) is documented as geth's canonical method but disagreed with a reference ordered trie on 2,213 of 3,000 random lists; it has no non-test callers. `hash.DeriveShaErigon` differs from the standard trie for elements that are empty or a single byte >= 0x80 (lcproof now refuses such elements before hashing). Owner: unassigned.

## P256VERIFY (0x100) accepted inputs of the wrong length -- FIXED outright (2026-12-06)

Before main 61cd9dfd, gov5 zero-padded P256VERIFY input shorter than 160 bytes
and ignored bytes after 160. EIP-7951 (and revm, geth) return empty output for
any length other than 160. Example triggers: a valid 160-byte input plus any
trailing bytes, or a valid input whose last byte is 0x00 truncated to 159
bytes; both returned 1 where every other client returns empty. Present at
47dfc73a and every earlier pin.

Ruling (coordinator, 2026-12-06): fixed outright, no activation height. Nobody
re-executes chain-94 history: rs and n42-26 start from the CP1 state, gov5
serves stored results, live blocks after the cutover run the same rule on all
three clients, and the next replay re-executes everything with the fixed code.

Residual: a gov5 resync of chain 94 from genesis with the fixed binary could
differ at a block that called 0x100 with an input that is not 160 bytes long.
None is known. A scan of the dry-run copy (HEIGHT 1..14,700,762, 35,077,424
txs) found 0 top-level txs to 0x...0100. Internal calls are not covered; the
next replay's hook must flag any call to 0x100 whose input length is not 160.

Shared vectors: /data/n42-build/audit-notes/devnet/p256-length-v2/ (11 cases,
sha256 4c45de7d...3568). Upstream suites through the P1 path: 2882/2882 after
the fix (branch test/p1-precompile-vectors).

## Static-jump fusion: two invariant caveats -- fusion stays ON for the cutover (2026-12-06)

The interpreter runs legacy code through a fused execution view cached by
CodeHash (internal/vm/fuse.go execView). An audit at main 801851ae found no
path where fused and unfused execution differ (152 txs + 2710 per-gas sweep
points byte-identical across plain, traced, fused-cold and fused-warm runs;
shared vectors /data/n42-build/audit-notes/devnet/fused-ops-v1/, sha256
6e3e685b...40da). Correctness rests on CodeHash == keccak256(Code) for every
frame, which holds on every production path. Two places do not enforce it:

1. Block-STM state reader reads code by address, not by hash
   (internal/parallel/state_reader.go:145-161), and speculative runs write the
   process-wide code-analysis cache. Harmless today (after EIP-6780 only 7702
   designators change code within a block, and they halt at pc 0 under both
   views) and ParallelEVM is off; Profile 1 refuses it at start-up.
2. Witness code hashes are never checked (modules/state/witness/
   state_reader.go:121-125, VerifyWitness). Only cmd/zkguest executes through
   it; any future in-node stateless execution of a peer-supplied witness must
   verify keccak(code) first.

Coordinator ruling: fusion ON for the cutover, with execView verifying
keccak(code) == CodeHash once per newly cached view (mismatch: no fusion,
error log, counter), the fused-ops vectors as a regression gate, and P1
refusing ParallelEVM. Prepared fallback, not merged: fix/p1-fusion-switch
e86e96a2 (fusion off on P1: +7% on an ERC-20 call, +35% on a tight jump loop).

Hit-side check (branch fix/fusion-hash-guard): the code-analysis cache entry
now records the length and the first and last 8 bytes of the code it was
built from, and both cache users check them.
Guaranteed: a full keccak256(Code) == CodeHash check before the first build
of an entry from either path (execView building the fused view, or
Contract.isCode building the bitmap-only entry when fusion is off, e.g. under
a tracer), and a length + edge-bytes comparison on every hit, allocation-free.
A failed check, at build or hit, counts n42_evm_fused_view_hash_mismatch_total
(now covering both paths), logs an error, computes the JUMPDEST bitmap
frame-local, runs unfused, caches nothing and leaves the existing entry alone.
With the cache enabled, isCode no longer reads the per-transaction jumpdests
map, which is keyed by hash alone. Entries stored through the exported
CodeAnalysisCache.Put carry no fingerprint and are never served to the
interpreter. Not guaranteed: a contract whose code differs from the cached
code only in the middle (same length, same first and last 8 bytes) is still
served the cached view or bitmap. That remains theoretical: it requires a
CodeHash/bytes mismatch on some path into the interpreter, and none is known
(caveats 1 and 2 above are the candidates).

## Gossip consensus carriers are forwarded and processed without a BLS bound or peer penalty (2026-12-09)

Checked on origin/main 6176b200.
- The hotstuff gossip validator (internal/consensus/hotstuff/gossip_validator.go,
  consensusTopicValidator ~309-358, field checks ~80-148) rejects only
  decode and field failures (signer index, 96-byte signature length, bitmap
  width, view 2^64-1). It Accepts Vote, CommitVote and Timeout before any BLS
  check, so members forward carriers with forged signatures.
- Each receiving node then verifies BLS synchronously on the subscription
  goroutine, under the engine mutex (service.go processGossipMessage /
  processConsensusMsg ~1574-1640; timeout.go processTimeoutWith ~212-260;
  voting.go individual and round-1 batch verification on the leader). There is
  no gossip rate limit and no verify pool. Bursts queue up to the
  16384-message subscription buffer (service.go consensusSubscriptionBuffer).
- A failed BLS check feeds nothing back to the peer score: the engine error is
  logged at Debug (service.go ~1630). Gossipsub P4 applies only to validator
  Rejects. The failed-aggregate cache (cert_cache.go, FailedAggregateCacheSize
  4096) keys on the aggregate, so a one-byte change costs a fresh pairing.
- An embedded advancing HighTC is verified before the carrier's own signature
  (engine.go processEmbeddedTC ~2035, called from processMessage ~1799). A
  non-advancing one is fixed on branch fix/verify-tc-before-record.
- learnValidatorPeer (service.go ~1686) runs before verification, so a forged
  carrier updates the rotor validator-to-peer map (routing only, not safety).
- /rpc/consensus_msg is bounded (per-peer limiter, 32 verify slots,
  consensus_msg.go consensusMsgVerifyInFlight) but also gives no penalty for
  answer 1.

**Impact:** liveness and CPU (pairings and engine-mutex time per forged
message), not safety. The same design exists on n42-rs and n42-26 (to be
confirmed by them).

**Status / mitigation:** the cutover manual requires the consensus p2p ports
of all members and the follower to be firewalled to fleet addresses, with no
external p2p peers, until fixed builds run; the issue is not reachable at the
cutover. Planned direction (not ruled): verify the carrier signature before
relay, or penalise on a failed BLS check; move learnValidatorPeer after
verification; dedup by the signed part (kind, view, sender), ruled for the
next pin set.

## Legacy H2-v4: restored JC kept if it verifies against the current set (2026-12-09)

Legacy H2-v4: since main bf374fcf a restored entry JC is verified against
the current set at restart and kept only if it verifies. Before bf374fcf it
was kept without verification. A JC journalled in an earlier epoch may now be
dropped (liveness only).

## Transaction index tail has no upper bound (2026-12-22)

Checked on origin/main 55aeeaeb9. Only affects nodes started with
N42_TXINDEX_TAIL=1; the tier is off by default.
- txlookup.Tail keeps every transaction hash of a block in memory until the
  sealer has written it to a segment (internal/txlookup/tail.go Add,
  internal/txindexer/indexer.go Add, called from internal/blockchain.go).
  Nothing limits it: when blocks arrive faster than segments are built, the
  heap grows for as long as the load lasts. It drains once the load stops.
- The sealer here is one builder: a 15 s tick, at most 8 segments per tick
  (txIndexSealInterval, txIndexSealMaxPerTick). An earlier bench note in the
  code of the perf branch puts one builder at about 250k transactions a second.
- Seen on the perf branch, which has a faster sealer (3 builders, 2 s tick):
  at about 11M transfers a second the tail went from 40M to 316M transactions
  in under two minutes, about 10 GB of heap. More builders move the limit,
  they do not remove it.
- Wanted: a cap on the tail (transactions or bytes). When it is reached, block
  production or admission slows down instead of the tail growing. The cap must
  not stall import of blocks that are already committed. A metric or log line
  for the tail size belongs with it.

## Command-line settings still lost with a --config file (2026-12-22, review F-4)

A start refuses when the config file contradicts an explicit vote floor,
miner, etherbase, datadir, keystore, chain or profile flag
(`cmd/n42/config_override.go`). Still open:

1. With any `--config` file, `appRun` never copies `--p2p.peer`,
   `--p2p.bootstrap-node`, `--p2p.denylist`, `--p2p.listen`, `--p2p.bootstrap`
   and `--p2p.key` into the config, even if the file does not mention them.
   mobileverify and coprocessor are not enabled by default either.
2. A file with `[]` for the consensus member peers or the p2p allow-peers
   silently empties `--consensus.member-peers` and `--p2p.allow-peers`.
3. `account list` and `account new` load the file without the check, so
   `account new` can write a key into the file's keystore.

Effect of 1 and 2: a validator without its static peers or member gate
(liveness and exposure, not signing). Until fixed, start validators without
`--config`, as the chain-94 launchers do.

## A leader's own block is not validated a second time (2026-12-22)

A follower votes in Round 1 only after its own execution of the block and in
Round 2 only after the durable import. A leader relies on the execution of its
own build plus the durable write: the write comes before the proposal, and its
commit vote waits for the write (`commitVoteAttested`). If the builder makes a
block that its own importer would refuse, the leader still votes for it, and
the followers refuse it. The effect is a lost view, not a wrong commit, as
long as fewer than a quorum run the same builder. Accepted for the cutover;
an import-path check of the own block is the possible fix.

## After a restart, no vote for a kept block that is still applied (2026-12-22)

`executedBlocks` is in memory. A block applied before a crash gets no new
executed notice, so this member stays silent on it for as long as the leader
re-proposes it, not for one view only as the comment at `p1Round1Executed`
says. A stall at one height with several restarted members can last until
another leader proposes a new block, or the same leader does: it drops a kept
block 60 s after its slot start (`HotStuff.ReproposalExpired`). Liveness only.

## A restored undecided commit: three narrow gaps (2026-12-22)

After a restart the undecided CommitQC is the lock, the committed QC in memory
and the block the vote rule waits on (`undecided_commit.go`). Open:

- That block replaces the own committed QC as the floor, and `CommitLineage`
  compares only with the marker. If the own commit was not canonical yet and
  the other block is on a branch that also descends from the marker, the
  conflict shows only when the second of the two is committed here. It needs a
  fork and a crash before the own commit was written.
- Nothing asks sync for the block; ordinary catch-up has to find it.
- A CommitQC that arrives only as the high QC of a timeout or a proposal
  raises the lock but is not counted as an undecided commit.

None is a commit-safety break.

## Should a node without a validator key relay the consensus topic? (2026-12-22, design question, nothing changed)

On profile 1 it does not. It subscribes only to the Decide topic (`decide_follower.go`),
a validator only to the consensus topic (`subscribeMessages`). A validator that
is connected only to such nodes gets blocks but no votes, Timeouts, proposals
or Decides, and nobody hears it. `hotstuff_consensus_peers` is 0 then, and
"NO CONSENSUS PEERS" is logged after a minute. The options for the next standard:

- **Keep it.** Validators need direct links to each other. Simple, and a node
  without a key spends nothing on consensus traffic. The operator must check
  the peer lists; the alarm shows a mistake.
- **Relay everything.** Validators may then hide behind their own nodes. A
  relay runs the topic validator before it forwards (AM36: decoding and field
  checks; a BLS check is optional there). It has the validator set already.
  Its cost is the consensus traffic itself, on every such node.
- **Validators also read the Decide topic.** The smallest change: such a
  validator follows the views and its own record rises, but its votes still
  reach nobody. It must treat a Decide from there like one from the consensus
  topic.

All three clients have to do the same, so it is a matter for the standard.

## `ethexec --parallel-evm` does not stop at Prague (2027-01-01, open; read from the code, not run)

`executeBlockParallel` (`internal/ethel/executor_parallel.go`) means to refuse
blocks from Prague on, because it has no receipts for the block-end requests.
It asks for the rules with `Rules(number)`, which takes the number for the
timestamp as well, so forks set by time are never seen: the refusal does not
fire, and the state commits run with the older rules. The mend is
`RulesWithTimestamp(header.Number.Uint64(), header.Time)`.

From Amsterdam on, the path also sums the receipts' gas where the header
carries `max(execution gas, state gas)` (EIP-8037). Such a block ends with
"gas mismatch", unless errors are skipped.

Only the offline replay tool has this path; it is experimental and off by
default. The node's own parallel executor is not affected: it runs Amsterdam
blocks serial (`parallelRulesUnsupported`). Two reasons hold that guard: the
two gas sums of EIP-8037, and the block access list (EIP-7928), which a
parallel run doesn't record. `TestEESTBlocksOnProfile1` in
`tests/` compares both of the node's paths, should that ever be lifted.

## eth-el on plain state: a payload on a side branch rebuilds the whole hashed state (2027-01-02, open; read from the code)

`newPayload` for a block whose parent isn't the head, or after an undone block,
clears both trie tables and calls `RebuildHashedState` inside the transaction
that is thrown away afterwards (`executePayloadDetailedModeWithParent` in
`internal/api/engine_state_adapter.go`). On a test network that takes
milliseconds. On a state of mainnet's size it would take hours, for every such
payload. The hashed state can go back by the recorded changes instead
(`UnwindHashedCanonical`), and will be the road for a node under a consensus
client; the plain road stays as it is.

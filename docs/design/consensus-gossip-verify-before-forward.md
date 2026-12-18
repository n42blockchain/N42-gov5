# Consensus gossip: verify before forward (design note, 2026-12-17; spec RULED 2026-12-18)

**Governing text:** the coordinator's ruling `RULING-flood-phase2-verify-before-forward-2026-12-18.md`
(audit-notes, 11 sections). It fixes the properties for all three clients; where this note and the ruling differ, the ruling
wins. This note keeps the gov5 analysis, the prototype (branch `perf/gossip-verify-proto`, not for merge) and its results.
The gov5 path to merge is the ruling's section 10: a new branch from main, flag default off, full log, second review, the
section-9 results, every code commit listed. The engine item (ruling section 7: vote and commit-vote evidence recorded by
every member, not only the leader) needs a design line ruled before code. R7 stays until every validator runs release 1.

Status: the production branch `feat/consensus-gossip-guard` (from main 0d7655831, flag default off) carries the
guard and amendment 1 point 2; its mechanism and section-9 results are in section 14. Earlier status (2026-12-17
text): design only, nothing implemented on main; see the prototype in section 11. This is phase 2 of the gossip-flood fix (docs/OPEN_ISSUES.md,
items 1 and 2 of the allowlist entry, and the open flood item). Phase 1, the connection allowlist, stays the
first line. R7 stays in force until this phase is in every client. Any change to what a member forwards is a
cross-client rule, so gov5 does not ship it alone.

## 1. Today

- The consensus and Decide topics carry pubsub validators (`internal/consensus/hotstuff/gossip_validator.go`,
  AM36). They decode, range-check fields and the signer index, and Ignore stale views. **BLS is not verified
  before forwarding** (AM36 item 2 made it optional). The handler verifies after delivery.
- So a member forwards any well-formed message from a configured peer, including:
  - a forged or garbage signature (the cost is paid by every receiver's handler, the relays forward it on);
  - **a validly signed message re-wrapped with another carried certificate**. The signing roots cover
    (identity, view, block hash, zero changes hash) for proposals, votes and commit votes, and (identity,
    view) for Timeout and NewView (`interop_v4.go`). The carried fields are outside them: Proposal
    JustifyQC, PrepareQC and TxRootHash; Vote and CommitVote HighTC; Timeout HighQC and HighTC; NewView TC.
- pubsub (v0.19.0) marks a message seen before its validation throttles. A flood that fills the queue can
  therefore make a member drop the honest copy that arrives later (OPEN_ISSUES item 4).

## 2. Goal

Placement (coordinator ruling 2026-12-17): verify-before-forward runs on RELAYS first. On a validator it may
run only behind the connection allowlist (phase 1), where every sender is one of a small configured set, and
only together with section 7. "A member" below means a node where it runs under that placement.

A member forwards a consensus message only when:
1. its own signature verifies against the exact validator set of its view;
2. every certificate it carries verifies;
3. it is the first copy of that signed content this member forwards.

Anything else is not forwarded. It is still handed to the local engine when the engine can use it, so this
member's liveness is unchanged. A message the member signed itself is never dropped for relayed traffic.

## 3. Proposed rules

1. **Signature before forward.**
   - In the topic validator, verify the BLS signature over the message's signing root, using the signer's
     key from the exact set for the message's view (`exactSetForViewLocked` semantics, read without the
     engine lock from a published snapshot of the sets).
   - Unknown or inexact set (an epoch the node has not seen yet): **Ignore**, but deliver locally through the
     existing late path, so the engine's own marking rules decide.
   - Failed signature: **Ignore** in the first release, **Reject** once every client verifies before
     forward (rule 6).
2. **Carried certificates.**
   - Verify each carried QC/TC against its own view's exact set, with aggregate verification and a cache
     keyed by (kind, view, block hash, signer bitmap, aggregate signature). The same certificate rides on
     many messages, so the cache makes this one verification per certificate.
   - A certificate that fails: Ignore (later Reject, rule 6).
3. **Two roots per key, with carried-certificate precedence (section 8)** (coordinator ruling 2026-12-17).
   - Key = (message type, view, signer index). Per key at most TWO distinct signing roots are forwarded: the
     first copy of each root whose signature and carried certificates verify is Accepted and forwarded.
   - The second root from the same signer in the same view is proof of equivocation and must reach every
     member and every engine's evidence path, so it is forwarded. A third or later root is not forwarded; it is
     delivered locally only (Ignore plus the late path), after its signature verifies.
   - A later copy of a forwarded (key, root) is forwarded only under section 8. Otherwise it is Ignored: not
     forwarded, no penalty, and delivered locally (Ignore plus the late path) when section 8 (a) or (b) allows
     it; any other copy is dropped.
   - The key set is pruned below the node's current view minus the late window (AM34 item 6).
   - Every local-only hand-off (third root, invalid carried certificate, unknown set, far future, section 8
     (a)/(b)) is of a
     message that already passed the sending peer's budget in the RPC inspector (section 7 (a)), so the
     hand-off to the engine is bounded by the same per-peer budget.
4. **Own messages first.** Locally published messages are validated inline by pubsub (`local`) and never wait in
   `validateQ`. Relayed traffic is bounded per configured peer before it reaches the shared queue (section 7),
   so it cannot delay or drop this member's own votes, commit votes, timeouts or proposals. Sizing or reserving
   workers is not relied on.
5. **Cost bound.**
   - One BLS verification is ~1 ms. Per view a member sees about n votes + n commit votes + n timeouts +
     1 proposal with a few certificates, ~3n + 4 verifications. With n = 7 that is ~25 ms of CPU per view,
     spread over the validation workers.
   - Duplicates are dropped by the key before verification.
   - Per-peer bound: a configured peer that sends more than k unverified-and-failed messages per view is
     disconnected for the view. The bound needs a measurement and is not part of the first release.
6. **Rollout and penalty.**
   - Release 1 forwards less and Ignores only. No penalty, because a member running an older version
     legitimately forwards unverified messages, and penalising it would cut honest peers.
   - Release 2, after all three clients verify before forward: invalid signatures and certificates are
     Rejected (peer score penalty). Each step is a coordinator ruling.
7. **No wire change.** Formats, topics and signing roots stay as they are. A verifying member and a
   non-verifying one interoperate. The only effect is that fewer copies travel.

## 4. Cross-client spec (to agree before code)

- The exact list of fields verified per message type (section 1's carried fields).
- The one-copy key and its pruning window.
- Ignore vs Reject per failure, and the release in which each becomes Reject.
- What "own message" means for each client's pubsub stack (rs: rust-libp2p gossipsub; 26: its stack), and
  how each keeps its own messages ahead of relayed ones.
- Peer id to signer index (section 8's signer's own copy, rules (a)/(b)): operator config in every client, used
  only to steer forwarding preference and budgets, never validity. gov5: the member list
  `--consensus.member-peers <index>=<peer id>` (`cmd/n42/cmd.go:159`), parsed by `ParseMemberPeerList`
  (`internal/consensus/hotstuff/member_gate.go:104`) into `MemberGateConfig.Indexes` (`member_gate.go:86`,
  wired at `internal/node/node.go:2149-2155`). rs: `--peer <index>=<peer id>`. Details per client: section 12 (3).

## 5. Tests

- **Unit, per message type:**
  - a valid message is Accepted once;
  - a forged signature is Ignored;
  - a valid signature with a re-wrapped carried certificate (valid and invalid variants) is Ignored and
    not forwarded;
  - an unknown-epoch message is Ignored and delivered locally;
  - own messages bypass the queue.
- **Flood:** `TestLivenessT2GossipFloodMemberKeySolo` and the T2 flood set. The member key floods valid and
  invalid copies. Pass: no own message dropped, commit cadence within the current bound, and the rate of
  forwarded copies falls.
- **Mixed fleet:** one verifying gov5 member among non-verifying members (pin) for 15 minutes of commits.
  Then all three clients verifying. Measure timeouts, commit cadence and CPU per view.

## 6. Coordinator answers (2026-12-17)

1. Release 1 is Ignore-only. Reject comes later, by a separate ruling once all three clients verify.
2. A valid signature with an invalid carried certificate is delivered locally (the engine already verifies
   carried certificates before use, on the pin and on main) and not forwarded. Dropping it outright would let
   a configured peer suppress an honest member's vote or Timeout by re-wrapping it first.
3. The per-peer failure bound comes after measurement, not in release 1.

## 7. The dropped-honest-copy class (pubsub v0.19.0, the version in main's go.mod)

The flood failure: a flooder fills validation, an honest copy is dropped, but its message id is already
marked seen, so the same honest copy from another peer is refused as a duplicate and the content is lost.
Sizing workers or reserving some was tried and does not hold under a sustained flood. What can be shown from
the v0.19.0 source:

- **Where a message can be dropped, and whether it is marked seen first** (`handleIncomingRPC`, `pubsub.go`;
  `validation.go`):
  1. App-specific RPC inspector (`WithAppSpecificRpcInspector`, `pubsub.go:1496`): runs first, on the whole
     RPC. A drop here happens before IDONTWANT and before any seen mark.
  2. `AcceptFrom` (`:1555`), blacklist, subscription filter: before seen.
  3. `rt.Preprocess` (`:1579`): sends IDONTWANT for messages of at least `IDontWantMessageThreshold` bytes
     (default 1024, `gossipsub.go:82`, `:876-911`) BEFORE validation.
  4. `validation.Push` (`validation.go:251-262`): a full `validateQ` drops the message BEFORE `markSeen`
     (`RejectValidationQueueFull`). A later copy of the same id is processed.
  5. `validate` (`:329`) marks it seen, then splits the validators. **Inline** validators
     (`WithValidatorInline(true)`) run right there on the validate worker, with no throttle (`:346-360`).
     **Async** validators (the default) go through the global throttle (`:369-376`) and the per-topic throttle
     (`validateSingleTopic`, `:480-488`). Both drop AFTER the seen mark (`RejectValidationThrottled`).
- **Today the hotstuff consensus validator is async**: `gossip_validator.go:60` registers it without
  `WithValidatorInline`. So the throttle drop after the seen mark, the failing case, applies today.

The specification (behind the allowlist, senders = the configured set S, |S| small):

- **(a) Per-configured-peer bounded queues with fair service.** An app-specific RPC inspector keeps one
  budget per configured peer: messages per window, for the consensus topics only. An RPC whose messages
  exceed the sending peer's budget is dropped at point 1: before IDONTWANT, before any seen mark, before the
  shared queue. A flooder exhausts only its own budget. Honest peers' budgets are untouched, and a dropped
  honest copy (if an honest peer ever overran) is not marked seen, so another peer's copy of it is still
  taken.
- **(b) Inline validation.** Register the consensus validators with `WithValidatorInline(true)`. The only
  remaining drop inside pubsub is then the full `validateQ` at point 4, which is before the seen mark. The
  bound that keeps it from filling: the sum over S of the per-peer budgets (in messages per window) times
  the per-message validation cost must stay below the validate workers' capacity per window, and the sum of
  budgets must stay below `WithValidateQueueSize`. With |S| = 6 peers, about 3n + 4 consensus messages per
  view per origin, and a verified-certificate cache, this is a measured number, not a guess. It goes into
  the spec with the measurement.
- **(c) IDONTWANT.** Set `IDontWantMessageThreshold` above the consensus maximum message size for these
  nodes, so a copy is never announced as "don't want" before it has been validated. Alternatively, show that
  under (a) and (b) no message is dropped after Preprocess. The first is simpler.
  Per client: section 12 (5) (required only where IDONTWANT would otherwise be sent before the pre-seen budget).
- **What this does not cover:** a message id is a hash of topic and data (`internal/p2p/message_id.go`), so a
  re-wrapped copy has a different id from the honest one. The seen mark of one never blocks the other.
  Section 8 decides which of them propagates.
- **If (a)-(c) cannot be shown by test** (a flood test where an honest copy arrives during a sustained flood
  from one configured peer and must be delivered and forwarded), the rule stays relay-only and is not run on
  validators.

## 8. Carried-certificate precedence (the "first copy decides" lever)

Attack: a configured Byzantine peer forwards an honest member's Timeout re-wrapped with a valid but LOWER
HighQC before the honest copy arrives. With "first verified copy wins", the honest copy with the higher
HighQC is only delivered locally. Beyond a full mesh (relays, followers, a partitioned member) the highest QC
then never arrives: a liveness lever.

Rule (coordinator ruling 2026-12-17):
- For each (key, root) (section 3, rule 3), keep the highest carried-certificate view forwarded so far, per
  carried field (HighQC, HighTC, JustifyQC, PrepareQC; a NewView's TC counts as its HighTC).
- A later copy of the same (key, root) is **re-forwarded** when it verifies and at least one carried
  certificate is strictly higher by view than any forwarded for that (key, root), and no field the earlier
  copies carried is lower (or missing). It is bounded to **2 re-forwards per (key, root)**. After that, later
  copies are not forwarded.
- **Prefer the signer's own copy.** A copy received directly from its signer (the pubsub sender's peer id is
  the signer's configured peer id, from the member list's `<index>=<peer id>` entries) is forwarded even if a
  copy of the same (key, root) was forwarded before. It counts toward the bound only when it adds nothing
  higher. This settles an honest Timeout re-sent with a higher HighQC: same key and root, higher HighQC,
  forwarded.
- **Local delivery is not bounded by the forward counters** (coordinator ruling 2026-12-17, second). A copy
  that is not forwarded is still delivered to the local engine (Ignore plus the late path) when:
  - (a) it came directly from its signer (sending peer id = the signer's configured id): always, whatever the
    forward counters say, at most once per (type, view, signer, carried certificate);
  - (b) its carried certificate is strictly higher by view than every one delivered locally for that key
    (forwarded copies count as delivered), and no field delivered before is lower.
  Both are refused only by the sending peer's budget. Without them a Byzantine peer re-wraps an honest
  member's Timeout with valid, slowly rising QCs (the first copy plus 2 re-forwards) and the honest copy with
  the highest QC, arriving after, is dropped even locally.
- TxRootHash on a proposal is not ordered. Proposals travel on the Rotor direct streams from the leader
  too. A gossip proposal copy whose TxRootHash differs from the forwarded one is not forwarded; it is
  delivered locally, and the engine's own checks decide.

## 9. Open before the spec goes to rs and 26

- The budget numbers in 7(a)/(b), from a measurement on the T2 flood set with inline validation.
- rs and 26: the equivalent of points 1-5 in their gossip stacks. The spec states the property (no drop after
  a seen mark; per-peer fairness), not the Go mechanism. Mapped in section 12.
- **For the coordinator:** on n42-26, with peer scoring on, an over-budget copy refused by the `inbound_transform`
  Err is scored as an invalid delivery for the sender (topic weight x `invalid_message_deliveries_weight` -10),
  which under a sustained flood graylists the flooder. That conflicts with "Ignore-only, no penalty" in release 1
  (section 6 item 1). Ruling needed: accept the penalty on 26 for the over-budget case only, or set the consensus
  topics' invalid weight to 0 while release 1 runs (joint note `gossip-g1-optionA-rs-26.md`, addendum).

## 10. Coordinator ruling on section 7 (2026-12-17)

The spec in section 7 is approved for a PROTOTYPE on a branch, not for merge: a per-configured-peer budget in
the RPC inspector before any seen mark, `WithValidatorInline(true)`, and the IDONTWANT threshold above the
consensus maximum size.

The proof is the flood test: a member key floods valid and invalid copies at the rates n42-26 measured
(3-4k messages/s). Pass:
- no honest message is lost, counted as honest copies delivered per member, not only commit cadence;
- no own message is delayed;
- the inline BLS cost (~1 ms per message on the read path) does not stall the pubsub loop. The per-peer budget
  must bound it, with the cost of an honest burst of 3n + 4 messages per view shown.

If the test cannot show this, the rule is relay-only. The note goes to rs and 26 as the cross-client spec
DRAFT only after the prototype result, with the numbers.

## 11. Prototype result (2026-12-17, branch perf/gossip-verify-proto, not for merge)

What was built, all behind `--p2p.consensus-gossip-guard` (`P2PConfig.ConsensusGossipGuard`, default off; with it
off the pubsub options and the validator are main's):
- (a) `internal/p2p/consensus_gossip_guard.go`: an app-specific RPC inspector with one token bucket per sending
  peer, consensus topics only (hotstuff consensus and H2-v4), 128 messages per 1 s, burst 128. Over-budget
  messages are cut out of the RPC (control messages and other topics stay): before IDONTWANT, before
  `validateQ`, before any seen mark. Since the two-lane ruling (section 12 (1)) each peer has two lanes: an
  own-signed lane (16 per 1 s, burst 16) for messages whose signer index, read by a snappy + SSZ decode that the
  hotstuff service injects, equals the index the member list maps to the sending peer; everything else, and
  own-signed overflow, on the relay lane (128 per 1 s).
- (b) `internal/consensus/hotstuff/gossip_guard.go`: the consensus validator registered with
  `WithValidatorInline(true)`. For a relayed message: signer BLS signature against the profile-1 set (Ignore on
  failure, never Reject); every carried certificate through the engine's cert cache (failure: Ignore and hand
  to the engine via the existing late path, nothing recorded); then section 3 rule 3 and section 8 as ruled:
  two roots per (type, view, signer), a third valid root local only; up to 2 re-forwards per (key, root) on a
  strictly higher carried certificate; the signer's own copy (peer id from the member list's
  `<index>=<peer id>` entries) forwarded, counting only when it adds nothing higher; a proposal copy with another
  TxRootHash local only; views more than 2 ahead local only. Local delivery as ruled in section 8 (a)/(b): a copy
  from its signer once per (key, carried certificate), and a copy with a carried certificate strictly higher
  than every one delivered locally for its key, both through the late path when not forwarded. A repeat of a recorded signature skips the
  pairing. Own messages bypass the guard (local publish validates inline anyway).
- (c) `IDontWantMessageThreshold` = gossip wire cap + 1.

Findings against the text above:
1. pubsub v0.19 has no "deliver locally, do not forward" verdict: Ignore withholds both. The prototype Ignores
   and hands the decoded message to the engine through the late-message channel (`processConsensusMsg`), as
   the stale path already does. A full late channel drops it (counted). Every hand-off is of a message that
   passed the sending peer's budget in the inspector, so it is bounded by that budget; the flood test asserts
   hand-offs <= messages admitted on every member (e.g. 535 of 2,976 in the 8 s run).
2. The first prototype keyed on (type, view, signer) with one root; the ruling (section 3 rule 3, section 8) is
   what is implemented now. Its cost: a forged copy naming an honest signer and a new block is a new root, so
   it now costs a pairing where the one-root key dropped it unverified. Validate time under flood rose from
   6-7% to 10-13% of one core per member, still bounded by the flooder's budget.
3. A flooding member's own equivocation competes with its flood for its own budget. In the middle of the
   flood only the copies that fit its budget enter (1-2 roots per type); every root an honest member forwarded
   reached every honest member. In a quiet view exactly 2 roots per type were forwarded and every member's
   engine recorded the proposal equivocation.
4. Re-wrap attack (rule (b)): the flooder re-wraps member 4's Timeout of view 101 with valid QCs of rising view
   (101, 102) and relays them first, burning that key's re-forwards, then relays member 4's own copy with HighQC
   103 before member 4 publishes it. Observed at each honest engine's entry point (what the handler model or the
   late path hands the engine): the highest HighQC delivered for (Timeout, 101, member 4) is 103 on all six
   members, in both cadences. The guard's (a)/(b) local-delivery counter reads 1 on members 0-3 and 5 and 0 on
   member 4 (the signer) in every flood run, consistent with one copy delivered but not forwarded. Without the
   guard the engines also see 103 (every copy is delivered), so the case guards against a regression the guard
   could introduce, not one main has.
5. Without the guard, the loss below is handler backlog (the serial handler verifies every forwarded flood
   copy and falls behind), not the section 7 throttle drop after the seen mark: in this harness pubsub dropped
   nothing (validateQ full 0, throttled 0).

Flood test: `TestConsensusGossipFlood` (`zz_gossip_flood_test.go`). Seven real `p2p.Service` members on
loopback TCP in a full mesh, production pubsub options and allowlist; six honest members run the real
validator on a profile-1 H2-v4 engine with real BLS keys (engines not started, view hint advanced by the
test, member gate with `<index>=<peer id>` entries); the subscription is drained by a handler model that
verifies each delivered message's signature serially, as the engine's gossip handler does, and hands verified
proposals to the engine's evidence hook (`observeProposal`). The seventh member floods at 3,500/s: 40% forged
signatures (valid G2 points, full pairing cost), 30% honest messages rewrapped with an invalid HighTC, 30% its
own valid equivocations and future-view votes. Honest burst per view: 6 x (Vote, CommitVote, Timeout) + leader
Proposal, PrepareQCMsg, NewView (with TC) and Decide = 22, plus the flooder's own 3 = 3n+4. Equivocation cases:
the flooder signs two, then a third distinct proposal, vote and commit vote, once mid-flood and once in the
first quiet view (mid-view, budget refilled); in those two views the honest leader does not propose. Member 0
re-sends its mid-flood Timeout twice with a higher HighQC. One process, 32 cores (taskset 32-63), nice 19.

Rerun after the (a)/(b) local-delivery change (2026-12-17 21:43-21:51 EST; the earlier run is in brackets where
it differs):

| run (3,500/s published) | honest delivered | latency p50 / p99 / max | handler busy | validate busy (1 core) | drops |
|---|---|---|---|---|---|
| 1 s views x 20, flood 15 s: off, no flood | 2200/2200 | 7.2 / 13.8 / 16.1 ms | 1.2% | - | none |
| off, flood | **1655/2200** (545 not delivered by run end + 2 s) | 3.33 s / 7.88 s / 7.89 s [2.69 / 7.28 / 7.29 s] | **99.6-99.7%** | - | none in pubsub |
| on, no flood | 2200/2200 | 9.9 / 16.5 / 18.3 ms | 1.3% | 2.8-3.0% | none |
| on, flood | **2200/2200** | **9.4 / 16.5 / 19.6 ms** [9.3 / 15.5 / 18.2] | 1.4-1.5% | 12.7-12.9% | budget 34.5k/member, Ignore ~2.0k, valQFull 0, throttled 0 |
| 8 s views x 7, flood 16 s: off, no flood | 770/770 | 7.1 / 12.3 / 12.7 ms; rerun 7.3 / 12.1 / 13.1 | 0.1-0.2% | - | none |
| off, flood | 770/770 | 9.7 ms / **7.45 s** / 7.45 s; rerun 9.5 ms / 6.90 s / 6.90 s | **99.6%** | - | none in pubsub |
| on, no flood | 770/770 | 9.5 / 15.2 / 16.4 ms; rerun 9.7 / 15.7 / 16.9 | 0.2% | 0.3-0.4% | none |
| on, flood | **770/770** | **9.7 / 20.2 / 22.2 ms; rerun 9.3 / 17.4 / 18.8** [9.4 / 16.7 / 17.8] | 0.2% | 10.0-10.5% | budget 31.6k/member, Ignore ~2.15k, valQFull 0, throttled 0 |

The 8 s run was repeated at 21:51 EST because its guard-on flood p99 (20.2 ms) was 5 ms above its no-flood run;
the rerun gave 17.4 vs 15.7 ms (+1.6 ms). Section 10's "within 1 ms" therefore holds at 1 s views and misses by
0.6-5 ms at 8 s views on this box; the spread between runs is larger than the margin.

Two-lane rerun (code 42422747d + test b7812856c, 2026-12-17 23:39-23:41 EST, 1 s views only). **rs took the PERF
slot at 23:39:17, 16 s after this run started, so its latency and CPU numbers are void** (the guard-off no-flood
baseline p99 rose to 33.6 ms); the pass/fail assertions held (`--- PASS`). The 8 s run of the two-lane code was
not done: the slot was held until after the 01:00 deadline.

| run (1 s views, 3,500/s) | honest delivered | flooder's own Vote / CommitVote / Timeout delivered per member | inspector own lane admitted / overflow / dropped |
|---|---|---|---|
| on, flood (mixed, section 11 mix) | 2200/2200 | - | - |
| on, relay-only flood + flooder's own votes, own lane on | 2190/2190 | **60/60 on all six** | 390-393 / 0 / 0 |
| same, own lane off (contrast) | 2190/2190 | **18/60 on all six** (22/60 in the earlier, also overlapped, run) | 0 / 0 / 0 |

The relay-only case: the flooder publishes 3,500/s copies that name honest signers (forged or rewrapped), which
empties its relay lane at every member (budget drops ~34k per member), and its own honest Vote, CommitVote and
Timeout mid-view every view. With the own lane they reach every honest member; without it only those of the
flood-free views and a few that catch a relay token arrive. The own-lane count also includes every honest
member's own messages to its peers (about 330 of the ~390).

The own lane also changes the mixed-flood run: the flooder's own equivocations now enter on its own lane, so in
the middle of the flood 2 / 2 / 2 roots were forwarded and the engine recorded the proposal equivocation on all
six members (before: 0-1 roots, no evidence), and validate time rose to 13.8-14.2% of one core (from 12.7-12.9%):
up to 16 more of the flooder's messages per second are admitted and verified.

With 8 s views the backlog without the guard drains inside the view (no loss) but delays honest messages up to
6.9 s, most of a view.

Equivocation, guard on (every honest member alike):

| case | roots forwarded P / V / CV | roots held P / V / CV | engine proposal evidence |
|---|---|---|---|
| 1 s run, mid-flood (view 110) | 0 / 1 / 0 [1 / 1 / 2] | 0 / 1 / 0 | 0 (no proposal root entered) |
| 1 s run, quiet view (118) | **2 / 2 / 2** | 3 / 3 / 3 (third via the late path) | 1 |
| 8 s run, mid-flood (view 104) | 1 / 2 / 0 [2 / 2 / 1] | 1 / 2 / 0 | 0 [1] |
| 8 s run, quiet view (105) | **2 / 2 / 2** | 3 / 4 / 3 | 1 |
| two-lane 1 s run, mid-flood (110) | 2 / 2 / 2 | 2-3 / 7 / 7-8 | 1 |
| two-lane 1 s run, quiet view (118) | **2 / 2 / 2** | 3 / 3 / 3 | 1 |

(21:43-21:51 rerun, brackets: the earlier run. Mid-flood, before the two lanes, the flooder's equivocations
compete with its own flood for one budget, so which of them enter varies run to run.)

**Limit: vote and commit-vote equivocation evidence is asserted at the guard level only; the mixed-fleet test
must show the engine's tracker records it.** The engine's vote evidence paths (`processVote`,
`processCommitVote`) run only on the view's leader and need its verified-vote tracker, which the unstarted
harness engines do not have (section 12 (4)). Re-sent Timeout: delivered to every member (counted in the honest totals); counted
re-forwards 0 on every other member (member 0 is the sender; the report prints -1 for it) (the direct copies come from the signer and add a higher HighQC), within the bound
of 2. Guard counters per member under flood: second roots 7-12, third-or-later roots 14-15 (local only).

Cost: one BLS verify 0.66 ms, one aggregate certificate verify 0.67 ms (single thread). One honest burst of 22
messages through the guard on a cold certificate cache: 17.4 ms (0.79 ms/message), so ~20 ms for 3n+4. The
budget bounds one flooding peer at 128 x 1.34 ms = 171 ms of validate time per second (17% of one core); all six
peers at full budget: 768 messages per second (below `validateQ` 1024), ~1.0 s of validate time per second,
spread over the validate workers (NumCPU).

Against the section 10 criteria, in this harness, with the guard on: no honest message lost (PASS, both
cadences); no own message delayed (1 s views: PASS, flood p99 16.5 vs 16.5 ms; 8 s views: +1.6 to +5.0 ms in the
21:47-21:51 runs, against +0.8 ms earlier, so not shown within 1 ms there); inline BLS bounded by the budget
(PASS: 10-14% of one core, no queue-full or throttle drop); a member over its relay budget still gets its own
votes to every member (PASS with the own lane, 1 s views, run overlapped by another slot as noted above).

Limits: IDONTWANT plays no part here because every consensus message is under 1 KiB; the engine still
re-verifies after delivery; a non-forwarded copy of a known root is dropped, not delivered once per distinct
carried certificate. Reproduce:

    N42_GOSSIP_FLOOD=1 N42_GOSSIP_FLOOD_RATE=3500 go test -tags nosqlite,noboltdb ./internal/consensus/hotstuff/ \
        -run TestConsensusGossipFlood -count=1 -v -timeout 20m
    # 8 s cadence: add N42_GOSSIP_FLOOD_VIEWS=7 N42_GOSSIP_FLOOD_VIEW_MS=8000

## 12. Per-client mechanism (rules unchanged)

The rules of sections 3, 7 and 8 are the same in all three clients. This section maps each property onto each
client's stack; it prescribes no mechanism. Sources: n42-26 `audit-notes/n42-26-gossip-vbf-mapping-20261217.md`,
rs `perf/rs/GOSSIP-VBF-MAPPING-rs.md`, and the joint rs + n42-26 note `audit-notes/gossip-g1-optionA-rs-26.md`.

1. **Pre-seen per-peer budget.** The property: a copy over its sending peer's budget is never marked seen and is
   never lost to local delivery.
   - gov5: the app-specific RPC inspector (per-peer token bucket, consensus topics, before IDONTWANT, `validateQ`
     and the seen mark) plus the inline validator (section 11). Every local-only hand-off is behind the inspector.
   - rs and n42-26 (rust-libp2p gossipsub, no fork), two layers:
     - substream backpressure on the gossipsub inbound substream, keyed by PeerId, applied between RPCs (n42-26
       prototypes it first; rs reviews and reproduces it);
     - the gossipsub `inbound_transform` hook as an exact per-peer, per-message budget. rs found that it runs before
       IDONTWANT and before the seen mark (libp2p-gossipsub 0.50.1 `behaviour.rs:1941`, `:1960`, `:1992`; n42-26's
       6348a0be `:1931`, `:1952`, `:1984`); an Err there leaves no seen mark and sends no IDONTWANT. The hook does
       not see the sender, so an outer behaviour wrapper records the PeerId in `on_connection_handler_event` before
       delegating (one handler event is one RPC from one peer).
     - Fallback: an over-budget message is delivered locally and never lost; only its forward is refused.
   - **Two lanes per peer (coordinator ruling, 2026-12-17, all three clients).** The property: own-signed copies
     from their signer are budgeted separately from relayed copies.
     - Own-signed lane: a message whose signer index equals the index operator config maps to the sending peer
       id. The index comes from a cheap decode of the message body (no BLS), the peer from the transport, so
       Anonymous / StrictNoSign mode is fine. Burst about 2x one signer's messages per view, re-sends included;
       refill per view or the equivalent rate. These messages are verified and forwarded normally and never
       compete with relayed traffic. When the own bucket is empty they fall back to the relay lane.
     - Relay lane: everything else, under the per-peer budget above.
     - A wrong peer-to-index mapping costs that member only the preference (its own messages share the relay
       lane), never validity.
     - Why: in a mixed fleet the member over budget may be an honest old-version forwarder; its own votes must
       not be collateral. n42-26 measured it (joint note, "Two lanes"): with the relay budget only, an honest old
       forwarder's own messages reached a 2-hop member 191/500; with the own lane 500/500, and the flooder's own
       votes 20/20.
     - gov5 prototype: both lanes in the RPC inspector (`internal/p2p/consensus_gossip_guard.go`). The hotstuff
       service injects the signer decoder (snappy + SSZ decode; Proposal, Vote, CommitVote, Timeout and NewView
       carry one signer, PrepareQC and Decide go on the relay lane) and the member gate's index map, so p2p does
       not import hotstuff. Own lane 16 per second, burst 16 (a signer sends at most 5 messages per view as leader;
       about 2x with re-sends, at one-second views); relay lane unchanged at 128 per second. n42-26 runs relay
       512/s burst 256 at n = 7 for reference.
2. **Verification placement is per client.** gov5 verifies inline (`WithValidatorInline`) on pubsub's validate
   workers. rs and n42-26 verify off the network/service task, on a worker pool with per-peer fair queues, and report
   the verdict asynchronously; rs runs BLS off the service task. The property in every client: own messages never
   wait behind verification of relayed copies (gov5: a local publish validates inline and never enters
   `validateQ`; rs: own messages never wait behind that pool).
3. **Peer id to signer index.** Operator config in all three clients. It steers forwarding preference (section 8,
   the signer's own copy, rules (a)/(b)) and budgets only, never validity: a message's validity is its BLS
   signature and certificates.
   - gov5 today: the member gate's `<index>=<peer id>` entries of `--consensus.member-peers`
     (`NodeCfg.ConsensusMemberPeers`; flag `cmd/n42/cmd.go:159`), parsed by `ParseMemberPeerList`
     (`internal/consensus/hotstuff/member_gate.go:104`) into `MemberGateConfig.Indexes` (`member_gate.go:86`), set
     by the node at `internal/node/node.go:2149-2155`. The prototype guard copies them into its signer map
     (`internal/consensus/hotstuff/gossip_validator.go:446-448`). An entry without an index gives no mapping for
     that peer: its copies are then never "the signer's own".
   - rs: `--peer <index>=<peer id>`.
   - n42-26: its configured peers (allowlist) with the same `<index>=<peer id>` form.
4. **Equivocation evidence.** The rule: every member that sees two roots for one (type, view, signer) records it,
   not only the leader. gov5's engine today:
   - Proposals: every member. `processProposal` calls `observeProposal` (`internal/consensus/hotstuff/proposal.go:427`,
     `proposal_equivocation.go:35`), and a stale one goes through `checkStaleProposal` (`proposal_equivocation.go:90`).
   - Votes and commit votes: **only the view's leader.** `processVote` returns at `voting.go:50` on a non-leader
     before the equivocation check at `voting.go:71`; `processCommitVote` likewise at `voting.go:444` before
     `voting.go:459`. The trackers are filled only by the leader's batch flush (`voting.go:120`, `:208`). The late
     path (`late_votes.go:102`, `checkLateSigned`) only looks at `closedLedViews`, views this node led. rs has the
     same limit (`voting.rs:247-251`, `:470-474`).
   - Timeout: **no equivocation kind** in gov5 (`equivocation_store.go:21-23`: vote, commit_vote, proposal) nor in
     rs (`equivocation.rs:21-30`).
   - So for votes and commit votes the rule is met at the gossip layer only: the guard forwards the second root
     to every member (section 11), but a non-leader's engine does not record it. Gap, for the mixed-fleet test or a
     follow-up. **Required: a design line before code** for any engine change that makes every member record
     vote and commit-vote equivocation (and for a Timeout kind). No engine code is changed by this prototype.
5. **7(c) is per client.** An IDONTWANT threshold above the consensus maximum is required only where IDONTWANT
   would otherwise be sent before the pre-seen budget. gov5 sends it in `Preprocess`, after the inspector but
   before validation, so the prototype raises it. In rs and n42-26 the `inbound_transform` budget runs before
   IDONTWANT, and rs delivers every Ignored copy locally, so an IDONTWANT cannot cost content. rs keeps its 1024 B
   threshold and the V9 wire vector that pins it (rs objects to 7(c) for this reason).


### 11.x Clean rerun under gov5's own slot (2026-12-18 01:18-01:26 EST, code ead4af097)

Run as a measurement turn under gov5's SLOT.lock (perf/RULES.md 2026-12-18), test binary built before the lock, box gate
before each leg (MemAvailable 129 G, kcompactd 0%, load1 1.0 and 5.2), swap-out delta 0 in both legs. Output:
`/data/n42-build/perf/gov5/runs/gossip-flood-20261217-2344/`. Flood 3,500 msg/s from one member.

| views | guard on, no flood: delivered, p99 | guard on, flood: delivered, p99 (delta) | guard off, flood |
|---|---|---|---|
| 1 s x 20 | 2200/2200, 15.46 ms | 2200/2200, 17.86 ms (+2.4 ms) | 1655/2200, p99 7.27 s |
| 8 s x 7 | 770/770, 16.13 ms | 770/770, 17.12 ms (+1.0 ms) | 770/770, p99 6.90 s |

Both cadences meet the ruled criterion (own-message p99 at most 5 ms above the same run's no-flood p99 and under 50 ms).
Validate time under flood 13.0-14.3% of one core per member (1 s views); validateQ full 0, throttled 0.

- Own lane: the flooder's own Vote/CommitVote/Timeout delivered 60/60 per member with the lane (1 s views; 20/60 without),
  21/21 at 8 s views (16/21 without). Own lane overflow 0.
- Equivocation: 2/2/2 roots forwarded (P/V/CV) on all six members both in the flood and in the quiet view, at both
  cadences; engine proposal evidence recorded on all six.
- Re-wrap attack: highest HighQC handed to every engine 103 on all six, at both cadences.

## 13. Vote equivocation evidence on every member (2026-12-18)

R1 and commit vote equivocation used to be recorded only by the view's leader (and, after the view closed, only
for views it led). Every member now keeps a side record per (round, view, voter), bounded to the current view
plus the late window (`lateVoteWindow`) and to two roots per key (`nonleader_equivocation.go`). The first copy
is stored unverified, so the normal path costs no BLS. A copy with a different block hash triggers individual
verification of both copies, and evidence is emitted in the leader path's shape and store key when both verify;
a copy of the same root with different signature bytes triggers one verification of the recorded copy (one of
the two is forged). A signature that is not 96 bytes is never stored or verified.

Bound (amendment 1, `/data/n42-build/audit-notes/RULING-flood-phase2-amendment-1-evidence-bound-2026-12-18.md`):
with the guard off, relays forward votes unverified and gossip carries no author, so the delivering peer
(`ConsensusEvent.From`, the gossip forwarder) is usually an honest relay and no per-peer bound decides anything;
a per-key bound stays ruled out. Each side-record view allows at most 4n+8 verifications, and an engine-wide
token bucket of 4n+8, refilled at most once per max(view advance, 1 s), stops a forger from multiplying the
per-view cap by the view-advance rate (its size follows the current set). A verified recorded root is never
deleted and an incoming copy is never dropped because of the bound; past it a copy may fill an empty first slot
but triggers no verification.

Stated limit: non-leader evidence is best effort. A forger who drains the engine-wide bucket (about 4n+8 forged
copies per second) stops NON-LEADER evidence in every reachable view for that refill interval; one who spends a
view's cap stops it for that view. The leader path is unchanged, so the result is never worse than before
(leader-only).
Until the guard runs on every validator, the leader's record remains the only guaranteed one. With the guard
on, copies carrying the verified flag skip re-verification and the bound: implemented on
`feat/consensus-gossip-guard`, see section 14.

Verification runs under the engine lock (`e.mu`), about 0.66 ms per BLS verify on the perf box, so up to
(4n+8) x 0.66 ms of lock hold per second. That is acceptable at today's |V| and view times. Moving it off the
lock (record under the lock, verify in a bounded worker, re-lock only to emit, as the AM42 timeout path does)
is required before |V| exceeds about 20 or views drop below about 500 ms, whichever comes first.

## 14. Production branch `feat/consensus-gossip-guard` (2026-12-18)

The prototype's final code ported onto main 0d7655831 as small commits, resolved against main's non-leader
evidence (section 13) and kind-keyed evidence; nothing cherry-picked. Flag `--p2p.consensus-gossip-guard`
(`P2PConfig.ConsensusGossipGuard`), default off. Bucket sizes unchanged: relay 128/s burst 128, own-signed 16/s
burst 16 (reasons in sections 11 and 12 (1)); optional overrides `ConsensusGossipBudget` / `WindowMs` /
`OwnBudget` / `OwnWindowMs` (0 = default).

Mechanism, as in section 11 (a)-(c) and section 12, with these differences from the prototype:
- **Flag off is exactly a guard-less node.** No guard is constructed, so the pubsub option list, gossip parameters
  (IDONTWANT threshold included) and raw tracer are unchanged (the per-drop-point consensus counters are attached
  only with the guard on), and `setupGossipGuard` returns no validator option (not inline) and leaves the hotstuff
  service without a guard. Tests: `TestConsensusGossipGuardOffOptions` (p2p), `TestGossipGuardOffIsMain` (hotstuff).
- **Amendment 1 point 2 (verified flag).** `gossipGuard.check` reports whether it verified the signer's own
  signature (a pairing, or bytes identical to the signature verified for the same key and root). The flag travels
  `decodedGossip.verified` / `lateGossip.verified` -> `processConsensusMsg` -> `ConsensusEvent.Verified` ->
  `msgTiming.verified`, through the future buffer (`futureMsg.gossipVerified`, kept apart from the buffer's own
  `verified`; a byte-identical flagged copy upgrades a buffered one) and the late path (`checkLateVote` /
  `checkLateCommitVote`) to the non-leader side record. There a flagged vote or commit vote is taken as verified
  with no pairing and without spending the per-view cap or the engine-wide bucket, when the voter's key in the
  record's set equals the profile-1 key the guard used (`gossipVerifiedKey`). It fills an empty slot verified;
  marks a recorded copy of its root verified (replacing one with other signature bytes, which was forged); against
  a verified first of another root it is evidence at once; against an unverified first of another root the first
  is still verified under the bound, and when the bound is spent the flagged copy takes that slot. A verified root
  is never deleted. Copies from other paths (direct stream, AM42 transport, a stale copy the validator sends to
  the late path before the guard) carry no flag and stay under the bound. With the guard off nothing sets the flag.
  The TODO(guard) in `nonleader_equivocation.go` is gone. Tests: `nonleader_equivocation_verified_test.go`
  (saturated bound + flagged pair -> evidence with zero pairings; same without the flag -> no evidence, unchanged).
- **Engine evidence in the flood test.** Delivered votes and commit votes go to each engine's non-leader side
  record with the guard's flag (`floodSideRecord`, after the arrival stamp); the test asserts one vote and one
  commit-vote equivocation of the flooder on every non-leader in the quiet view. This closes the ruling's
  section 11 gov5 item for non-leaders in this harness; the view's leader path (batch-flushed tracker) is still not
  run by the unstarted engines.

### 14.1 Section-9 results (gov5's own slot, 2026-12-18 06:11-06:20 EST)

Code c0437e8c8 (`feat/consensus-gossip-guard`), test binary built before the lock (sha256 in `env.txt`), one
process, taskset 32-63, nice 19. Gate: MemAvailable 128-129 G, kcompactd 0%, load1 0.0 / 1.4; swap-out delta 0 in
both legs. Warm-up: 3 s mesh graft and 3 views before the flood. One run per cadence (not >= 3). Output:
`/data/n42-build/perf/gov5/runs/gossip-guard-20261218-0556/`. Commands: `N42_GOSSIP_FLOOD=1
N42_GOSSIP_FLOOD_RATE=3500` on `-run TestConsensusGossipFlood`, then with `N42_GOSSIP_FLOOD_VIEWS=7
N42_GOSSIP_FLOOD_VIEW_MS=8000`. Both legs `--- PASS`.

| views | guard on, no flood: delivered, p99 | guard on, flood: delivered, p99 (delta) | guard off, flood | prototype clean rerun (11.x) delta |
|---|---|---|---|---|
| 1 s x 20 | 2200/2200, 14.78 ms | 2200/2200, 19.43 ms (+4.65 ms) | 1655/2200, p99 7.38 s | +2.4 ms |
| 8 s x 7 | 770/770, 14.96 ms | 770/770, 22.48 ms (**+7.52 ms**) | 770/770, p99 7.06 s | +1.0 ms |

| section 9 criterion | 1 s views | 8 s views |
|---|---|---|
| every honest copy delivered at every member | PASS (366-369 per member, 2200/2200) | PASS (770/770) |
| own-message p99 <= no-flood p99 + 5 ms and < 50 ms | PASS (+4.65 ms, 19.4 ms) | **FAIL on the +5 ms margin** (+7.52 ms; 22.5 ms < 50 ms) |
| flooder's own valid messages forwarded at the no-flood rate | PASS (own lane 60/60 per member; 20/60 lane off) | PASS (21/21; 17/21 lane off) |
| honest old-version forwarder keeps 100% of its own messages | PASS by proxy: the relay-only flooder's own messages 100% with the lane (own-lane overflow 0) | same |
| exactly two roots forwarded on equivocation, evidence recorded by the engines | PASS: 2/2/2 (P/V/CV) on all six, flood and quiet view; proposal evidence on all six; vote and commit-vote evidence 1/1 on every non-leader (leader: tracker not run) | PASS, same |
| burned re-forward leaves the highest certificate visible to every engine | PASS (HighQC 103 on all six) | PASS |
| no honest peer pruned, no mesh loss, no cross-connection stall | not measured beyond delivery (no loss, valQFull 0, throttled 0) | same |
| control messages of a backpressured peer still read in time | not measured separately | same |
| flag off = wire-identical | unit tests (options, params, validator); no wire capture | same |

Validate time under flood 13.8-14.2% of one core per member at 1 s views, 10.3-10.6% at 8 s views; budget drops
~34.3k (1 s) and ~31.6k (8 s) per member; Ignore ~2.18k; validateQ full 0, throttled 0; late-path hand-offs
711-725 (1 s), 512-541 (8 s), each below the budget-admitted count. Guard-off rows show zero pubsub drop counters
now because those counters exist only with the guard on.

The 8 s guard-on flood p99 (+7.5 ms) misses the +5 ms margin; the prototype's clean rerun gave +1.0 ms and its
earlier runs +0.8 to +5.0 ms at the same cadence, so the spread between single runs at 8 s views is about the size
of the margin. Not yet separated from noise: needs >= 3 interleaved runs in one slot, with and without the
`floodSideRecord` step (the only change on the measured path besides the flag plumbing).


### 14.2 Second review and amendment 2 (2026-12-18)

Fixes on top of 8c7633476, one commit each with its test (review
`audit-notes/REVIEW-consensus-gossip-guard-8c7633476-20261218-0632.md`, ruling
`audit-notes/RULING-flood-phase2-amendment-2-cert-only-and-clarifications-2026-12-18.md`). Not re-measured: the
section 9 turn is the coordinator's.
- **A / B1, certificate-only messages.** A PrepareQCMsg or Decide must carry a certificate of its own view and block
  hash, at a view other than 0, verified in its type's domain (vote for PrepareQC, commit for Decide). A failing copy
  is Ignored, not handed to the engine, and takes no root slot. The forward-ahead gate covers every type, Decide
  included, with no key state above current+2: a far Decide is forwarded only when its bound CommitQC verifies.
- **N1.** With the guard on, the H2-v4 Decide topic validator verifies the CommitQC (`VerifyH2V4Decide`, view 0
  refused) before Accept; a failure is Ignore.
- **S1.** A carried certificate at view 0 is absent in `carriedOf` / `carriedID`.
- **S7 strict (ruling point B).** A re-forward needs a strictly higher carried certificate, the signer's own copy
  included. Only a strictly higher copy received from the peer mapped to its signer passes the bound of two
  (bounded by that peer's own lane); no mapping, no exemption.
- **S9.** Local deliveries outside the forward path are bounded: each distinct third or later root once, at most 2
  per key (a repeat under rule (a)/(b) only); other TxRootHashes of
  a forwarded proposal root at most 2 distinct; bad-certificate copies once per key from relays, once per carried
  certificate from the signer's peer.
- **S6.** Stale (late window) and far-ahead votes and commit votes get the guard's signature check with no forwarding
  state: forged copies are dropped, genuine ones carry the verified flag.
- **S8.** Guard local hand-offs have their own queue (`gossipGuard.local`, 4096), drained next to the stale queue;
  a full queue is counted and warned.
- **N2 / N3.** Warnings when the guard runs without `<index>=<peer id>` entries, or on a chain that is not profile 1.
- **S2 (section 7(c)).** IDONTWANT threshold = `MaxConsensusWireMsg` + 1 (76,491 B), pinned by a hotstuff test;
  blocks and transactions above it keep IDONTWANT.
- **S4.** Idle buckets swept once a minute; every per-peer map capped at 4096 peers (shared overflow entry above).
- **S5.** The signer decode has its own per-peer budget (default relay + own budget per window), and no decode runs
  while the own lane is empty.
- **S3.** Guard on + peer scoring on (discovery on) + non-zero `BehaviourPenaltyWeight` refuses to start, naming
  `--p2p.consensus-gossip-guard`, `--p2p.no-discovery` and the weight; the weight is never zeroed.
- **N4.** Malformed and field-invalid messages are still Rejected; every guard check answers Ignore (test).
- **Flood test.** `floodSideRecord` runs on its own goroutine behind a buffered channel (it was on the subscription
  goroutine, inside the measured path); new certificate-only case: three forged PrepareQC and three forged Decide
  copies before the genuine ones, which must be the one root forwarded and reach every member.
- N5 unchanged (held).

### 14.3 Third review and coordinator rulings (2026-12-18)

Fixes on top of 102cce598 (review `audit-notes/REVIEW-consensus-gossip-guard-102cce598-20261218-0945.md`). They
supersede the S3 and S5 lines of 14.2. Not re-measured; the section 9 turn, relay-only leg included, is the
coordinator's.
- **NB1, decode budget behind the lane split** (superseded by 14.4 F1: the budget is gone). A decode that finds the peer's own message while its own lane has
  tokens is paid by the own lane; every other decode is charged to the shared budget, default 4096 per window
  (sized for the wire rate of a relayed flood; `P2PConfig.ConsensusGossipDecodeBudget`). When the shared budget is
  spent, an own-decode allowance (4 x OwnBudget) keeps decoding. The own-lane-empty skip is gone, so `OwnOverflow`
  and `OwnDropped` count again.
- **NB2, committed floor.** With the guard on, a Decide or NewView below the node's committed view minus
  `lateVoteWindow` is Ignored before any verification, creates no key and is not handed to the engine (it has
  committed past it). The same floor, from the follower's highest committed Decide, applies on the H2-v4 Decide topic.
- **NS1, behaviour penalty weight.** New `--p2p.behaviour-penalty-weight` (`P2PConfig.BehaviourPenaltyWeight`, nil =
  -15.92). Guard on + scoring on + non-zero weight refuses to start, naming `--p2p.consensus-gossip-guard` and
  `--p2p.behaviour-penalty-weight`; the operator passes 0 with the guard, so relays keep discovery and the rest of
  scoring. `--p2p.no-discovery` (no scoring) still satisfies the check on allowlisted validators. A positive weight
  is refused. Stated in both flags' help, the conf comments and docs/engineering/OPERATIONS_RUNBOOK.md.
- **NS2.** An unknown peer's new relay bucket starts at a quarter of the burst; mapped, allowlisted and static peers
  start full and never share the overflow entry.
- **Third roots.** At most 2 distinct extra roots per key are delivered locally (design note section 3; bound by
  coordinator ruling). Only a copy whose BLS check passed takes a slot; forged, undecidable or unverified copies
  never do. Two verified roots are all the engine needs for equivocation evidence, so the bound loses nothing.
- **Nits.** N-a: far-ahead Decides and the H2-v4 topic keep no per-key state, so every verified variant is forwarded
  (bounded by the per-peer budget), stated in comments. N-b: the concurrent-commit path takes the same extra-root
  decision. N-c: `ExtraRoot` counts extra-root slots taken. N-d: an extra root delivered from a relay is recorded under
  rule (a). N-e: the own-copy exemption is bounded by the distinct strictly higher verified certificates and the
  peer's budget. N-f: every timed flood leg asserts zero side-record stalls. N-g: the certificate-only flood case
  adds a mismatched-view Decide and asserts a BadCert rise of at least the forged count per member.

### 14.4 Fourth review and coordinator rulings (2026-12-18)

Fixes on top of 31f9b0dd2 (review `audit-notes/REVIEW-consensus-gossip-guard-31f9b0dd2-20261218-1015.md`). Not
re-measured; the section 9 turn is the coordinator's.
- **F1, own lane at any relayed rate (signer peek).** The third-round decode budget capped a mapped peer's decodes
  at 4096 + 4 x 16 = 4160 per window, so a relayed flood above that could hide its own messages. A fixed margin was
  not accepted; the signer is now read by a peek, not a decode. The gossip data is one snappy block, whose copy
  elements only reference output already produced, so a decoded prefix can be produced alone; the decoded envelope
  is `type(1) || len(4) || payload`, and every signed payload is `view(8)`, one length-prefixed field (block hash,
  high QC or timeout certificate; a Proposal has two: block hash, justify QC), then the uint32 signer. PrepareQC and
  Decide have no signer. `hotstuff.peekConsensusSigner` decodes at most 1 KiB of prefix (an honest NewView with a
  512-member TC needs about 420 B) and validates nothing else; a copy it labels own still gets the full decode and
  every check in the topic validator, and a forged label only moves a copy to the peer's own 16/s lane. Cost at 512
  members (`go test -bench BenchmarkSignerPeek -benchtime 20000x`, under slotwatch): 68 ns Vote, 145 ns Proposal,
  174 ns NewView, no allocation; the full snappy + SSZ decode it replaces is 2.1-2.2 us with 19-21 allocations.
  The inspector peeks every consensus copy of a mapped peer before any budget is charged, so the own lane holds at
  any relayed rate and only the relay lane sheds; the decode budget, the own-decode allowance,
  `P2PConfig.ConsensusGossipDecodeBudget` and `DecodeSkipped` are removed. Test: five own messages behind
  20 x (relay + own budget) relayed copies all reach the own lane. A config file that still sets the removed key
  `consensus_gossip_decode_budget` loads without error: `conf.LoadConfigFromFile` decodes YAML without
  `KnownFields(true)`, so the key is silently ignored (no warning).
- **The real bound (N5).** The peek runs in the RPC inspector, on pubsub's event loop, once per consensus copy from
  a mapped peer, at most about 175 ns and 1 KiB of output per copy whatever the message size. Nothing caps the copy
  count but the peer's bandwidth and pubsub's RPC limits: a copy is at least about 100 wire bytes, so a mapped peer
  saturating 1 Gbit/s with minimal copies costs at most about a fifth of a core. The full snappy + SSZ decode (and
  BLS) runs only in the topic validator, on copies the per-peer budgets admitted (128/s relay + 16/s own); for a
  large proposal that decode is far more than a few microseconds, which is why it is not on the inspector path. The
  earlier comment ("a few microseconds, a header read") was wrong and is removed.
- **F2, NewView forwarding floor in a commit stall.** For NewView only, the forwarding floor is
  `max(committed - lateVoteWindow, current - lateVoteWindow - 1)`: during a commit stall the committed floor stops
  while views advance by TC, so replays of the stall's NewViews were verified, keyed below the prune floor and
  forwarded again. A NewView between the two floors is not forwarded and keeps no key, but still reaches the engine
  (a forwarding floor; local delivery unchanged; counted as `StaleNewView`). Decide keeps the committed floor; the
  H2-v4 floor is unchanged. Stall test: commits at 100, views at 130; replays not forwarded and still delivered;
  recent NewViews forwarded; a node lagging at 110 forwards the views it has not passed and gets the leaders' later
  NewViews.
- **N1.** Both adoption unwinds re-note the committed hint after restoring the round state (test).
- **N3.** `--p2p.behaviour-penalty-weight` shows `-15.92 (unset)` as its default; NaN and +-Inf are refused like a
  positive weight.

### 14.5 Fifth review (2026-12-18)

Fixes on top of 270a10382 (review `audit-notes/REVIEW-consensus-gossip-guard-270a10382-20261218-1015.md`).
- **S1.** A NewView between the two F2 floors was handed to the engine unchecked, so forged copies during a stall
  made the engine verify forged certificates under `e.mu`. The validator now checks the leader's BLS signature
  there, off the engine lock: a bad signature drops the copy, a good one is handed off as verified. Still a
  forwarding floor only (no key, no forward). Test: forged copy not handed to the engine, genuine one handed off
  verified.
- **N1.** Named hostile snappy blocks (copy offset past the output, varint above 2^32 and overflowing, declared
  total below the prefix) and `FuzzPeekConsensusSigner` (peek fails or equals `consensusMsgSigner` whenever the
  full decode succeeds; seed corpus only under go test).
- **N2.** The signer decoder takes no encoding; the own-signed lane is installed only for
  `*encoder.SszNetworkEncoder`, otherwise it stays off with a warning.
- **N3.** The removed `consensus_gossip_decode_budget` key is ignored silently by the non-strict loader (14.4).

### 14.6 Sixth review (2026-12-18)

Fixes on top of 65e3a074e (review `audit-notes/REVIEW-consensus-gossip-guard-65e3a074e-20261218-1025.md`).
- **S1, completed.** The leader's signature covers only the view, so a genuine NewView re-wrapped around a forged
  `TimeoutCert.HighQC` still reached the engine. Below the F2 floor a NewView is now handed off only if its
  `Leader` is the leader of its view, the leader's signature verifies and its carried certificates verify
  (`verifyCarriedCerts`, engine certificate cache), all off the engine lock; any failure drops it. Test: a
  re-wrapped NewView with a forged HighQC and one signed by a non-leader member are not handed off; the genuine one
  is, verified.
- **N-a.** The own-signed lane is enabled for `encoder.SszNetworkEncoder` by value or by pointer.
- **N-b.** The off-path signature counter is `signerSigVerified` and counts these NewViews as well as stale and
  far-ahead votes.

### 14.7 Seventh review (2026-12-18)

Fixes on top of f1969aec2 (review `audit-notes/REVIEW-consensus-gossip-guard-f1969aec2-20261218-1030.md`).
- **S1, TC of a stall-window NewView.** A NewView below the F2 floor is handed off only if `TimeoutCert.View` is
  non-zero, certifiable and `viewAfterTC(TimeoutCert.View) == View` (the rule `processNewView` applies on the
  forward path), and its HighQC verifies explicitly (a view-0 HighQC must be the genesis QC). A view-0 TC used to
  skip the HighQC, which the engine's late path (`adoptLateNewViewQC`) verifies under `e.mu`.
- **View-0 certificates on every path.** `verifyCarriedCerts` treated any view-0 certificate as absent, so a genuine
  vote, timeout, proposal or NewView re-wrapped with a view-0 HighTC around a forged HighQC was forwarded on the
  main path. A view-0 QC must now be the genesis QC and a view-0 TC must be empty (no signers, no signature, empty
  HighQC); anything else takes the bad-certificate path. Honest nodes start at view 1 and never certify view 0.
  Where a view-0 certificate is still treated as absent: `carriedOf` and `carriedID` (only empty ones reach them on
  the verified path), `certOnlyBinding` and the H2-v4 Decide check (dropped, never handed off). In the engine a
  view-0 certificate is never verified or adopted (`processEmbeddedTC`, `verifyEmbeddedQC`, `adoptEmbeddedQC`), so
  a copy handed off with one costs no pairing under `e.mu`.

### 14.8 Off-path hand-offs verify carried certificates (coordinator ruling, 2026-12-18)

Every copy handed to the engine off the forwarding path now passes `verifyCarriedCerts` off the engine lock first
(`offPathCertsOK`: certificate cache, view-0 certificates must be empty) and is dropped if it fails. Forged
certificates can be unique per copy, so the engine's failure cache does not bound the pairings they would cost
under `e.mu`. The paths:
- stale votes and commit votes (late window) and far-ahead ones inside the future window: signature (review S6),
  then the carried HighTC;
- far-ahead Proposals (JustifyQC, PrepareQC), Timeouts (HighQC, HighTC) and NewViews (TimeoutCert and its HighQC)
  inside the future window: carried certificates only; a copy that passes is still delivered locally without a
  signature check, as before;
- NewViews below the F2 floor (14.6, 14.7) and far-ahead Decide/PrepareQC (unchanged) already did.

With no known validator set nothing can be verified and the copy goes on as without the guard (as on the main
path, counted as `UnknownSet`). Test: `TestGossipGuardOffPathCarriedCerts`, one forged and one genuine copy per
hand-off kind.

Not changed: the bad-certificate local delivery of ruling section 4 (`badCertLocalOrDrop`) still hands a copy whose
signature verified but whose certificate failed to the engine, bounded per key (`guardMaxBadCertLocal` relayed
copies, and the signer's own copy once per distinct carried certificate, within its own-lane budget).

### 14.9 Amendment 4: optional certificates are stripped, not verified by the engine (2026-12-18)

Ruling `audit-notes/RULING-flood-phase2-amendment-4-strip-optional-cert-2026-12-18.md` (eighth review SF1/SF2).
- **Rule.** A copy whose signature verified but whose optional carried certificate failed (the HighTC of a Vote,
  CommitVote or TimeoutMessage; `optionalCertSlot`) is delivered locally with that certificate removed, at most once
  per (type, view, signer, root), never for a root already forwarded for the key, for at most 4 roots per key
  (`guardMaxStrippedRoots` = forwarded roots + local extra roots), and is not forwarded. This holds on the main
  bad-certificate path (`check`) and the off-path routes (stale and far-ahead votes and commit votes, far-ahead
  Timeouts; `offPathCerts`). A far-ahead Timeout has its signature verified before it is stripped. The engine thus
  receives the genuine signed message and never verifies a forged certificate, whatever number of distinct
  certificates a sender forges, so the per-carried-certificate rule-(a) delivery of the old bad-certificate path
  (`badCertLocalOrDrop`, removed) no longer bounds anything.
- **Validity-defining certificates stay drop-on-fail.** Proposal JustifyQC and PrepareQC, the NewView TC and the
  Timeout HighQC: a copy whose one of these fails is dropped, not forwarded, not delivered, and takes no slot, so a
  genuine copy from another peer is unaffected (`verifyCarriedCertsSplit` reports the two classes separately).
- **Why stripping is sound.** The HighTC is not in the signing root of any of the three types, so removing it changes
  no byte the signature covers, and the engine verifies the stripped copy against the same message:
  - signing roots: `voteSigningMessage(view, blockHash)` (internal/consensus/hotstuff/interop_v4.go:124),
    `commitSigningMessage(view, blockHash)` (interop_v4.go:131), `timeoutSigningMessage(view)` (interop_v4.go:138);
    the guard keys and checks the signature with these (gossip_guard.go `gossipGuardKey`), and the engine checks
    Vote, CommitVote and Timeout signatures with the same functions: on the main path in `processVote`
    (internal/consensus/hotstuff/voting.go:78, :119 and :132), `processCommitVote` (voting.go:468) and
    `processTimeout` (timeout.go:246), and in the future-buffer pre-check `checkFutureMsg` (engine.go:932-936);
  - the HighTC is optional on the wire (`encodeOptionalTC` / `decodeOptionalTC`, codec.go:188: an absent field decodes
    to nil), honest messages carry no HighTC when the node holds no TC, and the engine skips a nil HighTC
    (`processEmbeddedTC`, engine.go:2817-2821).
  What a stripped copy loses is only the piggybacked TC (SyncInfo), which the node gets from any honest copy or
  NewView instead.
- **Tests.** `TestGossipGuardStripOptionalCert`: a genuine late vote with a forged HighTC is handed off once,
  stripped; the same vote re-wrapped with another forged HighTC from the signer's own peer is not handed off again; a
  Timeout whose HighQC fails is dropped; a Timeout with only a forged HighTC is delivered stripped and the genuine one
  is still forwarded. `TestGossipGuardOffPathCarriedCerts` and `TestGossipGuardLocalDeliveryBounds` updated.
- **Mixed fleet (ninth review N2).** A pin-version member that always piggybacks a HighTC that fails verification
  has every copy of its votes stripped and delivered locally by a guard node, never forwarded (the guard cannot
  forward modified bytes), so behind relays its votes stop at the first guard hop; the mixed-fleet plan (section 10)
  must account for this (e.g. those members peer directly with the leaders, or are upgraded first).
- **Interop (amendment 4 point 4).** The view-0 emptiness rule (14.7) assumes all three clients encode the genesis QC
  and an absent HighTC as empty; to be confirmed per client before guard nodes run in a mixed fleet.

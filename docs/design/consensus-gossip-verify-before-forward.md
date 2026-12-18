# Consensus gossip: verify before forward (design note, 2026-12-17, DRAFT for review)

Status: design only, nothing implemented. This is phase 2 of the gossip-flood fix (docs/OPEN_ISSUES.md,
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
3. **One copy per signed content, with carried-certificate precedence (section 8).**
   - Key = (message type, view, signer index, signing-root hash).
   - The first copy whose signature and carried certificates verify is Accepted and forwarded.
   - A later copy with the same key is forwarded only under section 8. Otherwise it is Ignored: not
     forwarded, no penalty, still delivered locally once per distinct carried certificate.
   - The key set is pruned below the node's current view minus the late window (AM34 item 6).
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

Rule:
- For each key (section 3, rule 3), keep the highest carried-certificate view forwarded so far, per carried
  field (HighQC, HighTC, JustifyQC, PrepareQC).
- A later copy with the same key is **forwarded** when it verifies and at least one carried certificate is
  strictly higher by view than any forwarded for that key, and none is lower than the forwarded one in a
  field where the earlier copy carried one. It is bounded to **2 extra forwards per key**. After that, later
  copies are delivered locally only.
- **Prefer the signer's own copy.** A copy received directly from its signer (the pubsub sender's peer id is
  the signer's configured peer id) is forwarded even if a copy with the same key was forwarded before. It
  counts toward the per-key bound only when it adds nothing higher.
- TxRootHash on a proposal is not ordered. Proposals travel on the Rotor direct streams from the leader
  too. A gossip proposal copy whose TxRootHash differs from the forwarded one is not forwarded; it is
  delivered locally, and the engine's own checks decide.

## 9. Open before the spec goes to rs and 26

- The budget numbers in 7(a)/(b), from a measurement on the T2 flood set with inline validation.
- rs and 26: the equivalent of points 1-5 in their gossip stacks. The spec states the property (no drop after
  a seen mark; per-peer fairness), not the Go mechanism.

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

## 11. Vote equivocation evidence on every member (2026-12-18)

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
on, copies carrying the verified flag will skip re-verification and the bound (not implemented yet).

Verification runs under the engine lock (`e.mu`), about 0.66 ms per BLS verify on the perf box, so up to
(4n+8) x 0.66 ms of lock hold per second. That is acceptable at today's |V| and view times. Moving it off the
lock (record under the lock, verify in a bounded worker, re-lock only to emit, as the AM42 timeout path does)
is required before |V| exceeds about 20 or views drop below about 500 ms, whichever comes first.

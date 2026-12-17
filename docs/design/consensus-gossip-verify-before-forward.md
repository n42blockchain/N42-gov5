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
3. **One copy per signed content.**
   - Key = (message type, view, signer index, signing-root hash).
   - The first copy whose signature and carried certificates verify is Accepted and forwarded.
   - A later copy with the same key and different carried fields is Ignored: not forwarded, no penalty,
     still delivered locally once per distinct carried certificate, so a higher HighQC is not lost.
   - The key set is pruned below the node's current view minus the late window (AM34 item 6).
4. **Own messages first.**
   - Locally published messages skip the queue (they are already signed and verified by construction).
   - The validator's concurrency and the per-topic throttle are sized so relayed verification can never
     delay or drop this member's own votes, commit votes, timeouts or proposals. Concretely: a separate
     priority path, or a reserve of the validation workers that relayed traffic cannot take.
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

## 6. Open questions for the coordinator

1. Release 1 Ignore-only, Reject later: agreed?
2. Should a message with a valid signature and an invalid carried certificate be delivered locally (the
   engine verifies and drops the certificate) or dropped outright?
3. Is a per-peer failure bound (rule 5) wanted in release 1, or only after measurement?

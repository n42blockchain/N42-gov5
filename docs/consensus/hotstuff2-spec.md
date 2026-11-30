# HotStuff-2 Spec ↔ Implementation Map

This document maps the HotStuff-2 paper's safety/liveness rules onto the
N42 implementation in `internal/consensus/hotstuff/`. It exists so that any
reviewer can verify, rule-by-rule, that the code enforces what the paper
requires, and to make the gap between paper and implementation explicit
where one exists.

All `file:line` references are relative to `internal/consensus/hotstuff/`
and describe the tree at v1.3.1. Line numbers drift; the function name is the
stable key.

**Reference paper:** Dahlia Malkhi and Kartik Nayak, *"HotStuff-2: Optimal
Two-Phase Responsive BFT"*, IACR Cryptology ePrint Archive 2023/397, 2023.
<https://eprint.iacr.org/2023/397>

The N42 implementation is **not** a literal port. It uses the paper's
2-round flow but with engineering choices (BLS aggregation, batch
verification, adaptive pacemaker, leader tenure, GossipSub + Rotor relay,
piggybacked PrepareQC, double-vote tracker, durability-gated voting, a
write-ahead vote journal) that the paper does not prescribe. Those choices
are called out in §3 *Differences from the paper*.

## Phase model

The paper presents a 2-round protocol:

```
Round 1 (Prepare):  Leader proposes block → validators vote → PrepareQC
Round 2 (Commit):   Leader broadcasts PrepareQC → validators commit-vote → CommitQC → block decided
```

The implementation tracks per-view phases as `types.go:47-55`:

| Constant                       | Meaning                                                   |
|--------------------------------|-----------------------------------------------------------|
| `PhaseWaitingForProposal`      | Validator initial state, awaiting leader proposal        |
| `PhaseVoting`                  | Leader has proposed; collecting Round 1 votes            |
| `PhasePreCommit`               | PrepareQC formed; collecting Round 2 commit votes         |
| `PhaseCommitted`               | CommitQC formed; block committed (terminal for the view) |
| `PhaseTimedOut`                | View timed out; collecting timeout messages               |

`RoundState` (`round_state.go:21`) holds the three pieces of safety
state required by the paper: `currentView`, `lockedQC` (the safety lock),
`lastCommittedQC`. It also holds the implementation's stronger
no-equivocation discipline: `votedInView`/`votedHash` and
`commitVotedInView`/`commitVotedHash` (one Round 1 + one Round 2 vote per
view, with the block hash voted for; see SR9) and `highestTimeoutView` (no
vote in a view this node already sent a Timeout for, "E7a"). These are the
node's vote commitments and are journalled to disk before the corresponding
message leaves the node (§4).

---

## §1 Safety Rules

### SR1 — Voting Rule

> A validator votes for a proposal only if `proposal.justify_qc.view ≥ locked_qc.view`.

| Field | Value |
|-------|-------|
| **Implementation** | `RoundState.IsSafeToVote` — `round_state.go:239` |
| **Call site (arrival)** | `processProposal` — `proposal.go:301` (rejects with `SafetyViolationError`) |
| **Call site (held vote)** | `deferredVoteSafe` — `proposal.go:513`; re-runs the rule at cast time (v1.3.1 G4, below) |
| **Existing test** | `TestRejectSafetyViolation` — `hotstuff_test.go:1136` |

```go
// round_state.go:239
func (rs *RoundState) IsSafeToVote(justifyQC *QuorumCertificate) bool {
    return justifyQC.View >= rs.lockedQC.View
}
```

`processProposal` calls `IsSafeToVote` *after* it has verified the
proposer's BLS signature on the proposal (`proposal.go:280`) and the
aggregate BLS signature on the embedded `justify_qc`
(`verifyQCAnyDomainWithSet`, `proposal.go:293`). This ordering matters: a
malicious proposer cannot bypass SR1 by sending a forged `justify_qc`,
because the BLS check runs first.

### SR2 — Lock Rule

> Whenever a validator sees a PrepareQC, it updates `locked_qc` (monotonically).

| Field | Value |
|-------|-------|
| **Implementation** | `RoundState.UpdateLockedQC` — `round_state.go:212` |
| **Proposal path** | `processProposal`: proposal's justify_qc — `proposal.go:320`; piggybacked PrepareQC — `proposal.go:324-325` |
| **Leader path** | `tryFormPrepareQC` (leader self-update on quorum) — `voting.go:254` |
| **Follower commit-vote path** | `processPrepareQC` — `proposal.go:766` |
| **View-change paths** | `processNewView` (TC's high_qc) — `timeout.go:674`; `tryFormTCAndAdvance` — `timeout.go:815`; TC adopted from SyncInfo — `engine.go:1896`; `tryQCViewJump` — `engine.go:1953` |
| **Decide path** | `processDecide` — `timeout.go:736` (plus `RoundState.Commit`, `round_state.go:100`, which also raises the lock) |
| **Adoption paths (v1.3.1 G2)** | `adoptTimeoutHighQC` (`timeout.go:353`) and `adoptVerifiedQC` (`timeout.go:370`); see G2 below |
| **Existing test** | `TestByzantine_LockMonotonic` — `byzantine_test.go:16` |

```go
// round_state.go:212
func (rs *RoundState) UpdateLockedQC(qc *QuorumCertificate) {
    if qc.View > rs.lockedQC.View {
        rs.lockedQC = qc.Clone()
    }
}
```

The `qc.View > rs.lockedQC.View` guard enforces monotonicity: an attacker
cannot push the lock backwards by replaying an older PrepareQC. Every
caller that raises the lock from a received certificate has verified that
certificate first.

### SR3 — Two-Phase Commit

> A block is committed when, in the same view, both PrepareQC and CommitQC have formed. No third phase.

| Field | Value |
|-------|-------|
| **Round 1 → PrepareQC** | `tryFormPrepareQC` — `voting.go:223` |
| **Round 2 → CommitQC**  | `tryFormCommitQC` — `voting.go:508` |
| **Phase transition** | `EnterPreCommit` (`round_state.go:95`) at PrepareQC formation; `Commit` (`round_state.go:100`) at CommitQC formation |
| **Existing test** | Happy-path multi-node consensus in `chaos_test.go` |

The paper's "no third phase" property is enforced structurally: there is
no `PreCommitQC` or third-round message type in `types.go`. After
`tryFormCommitQC` succeeds, the leader calls `RoundState.Commit`, broadcasts
`Decide` (`voting.go:540-548`) and advances to the next view. Replicas
receiving `Decide` jump straight to `PhaseCommitted` via `processDecide`
(`timeout.go:689`). A `Decide` for an already-left view is not committed but
its CommitQC still raises the lock (`adoptLateDecideQC`, `timeout.go:763`; G2).

### SR4 — View Change

> The new leader uses the highest `high_qc` from the TC as its `justify_qc`.

| Field | Value |
|-------|-------|
| **TimeoutMessage carries `HighQC`** | `sendTimeout` — `timeout.go:78` (re-broadcast) and `timeout.go:167` (first send); both set `HighQC: e.roundState.LockedQC().Clone()` |
| **TC builder picks highest** | `TimeoutCollector.BuildTC` / `buildTC` — `quorum.go:357`, `quorum.go:398` (the `highestQC == nil \|\| entry.highQC.View > highestQC.View` selection at `quorum.go:437`; the chosen QC is verified at `quorum.go:455-457`) |
| **Profile 1 builder** | `BuildTCWithMessagesStrict` (`quorum.go:378`) — every counted timeout's high QC must verify, no genesis fallback (AM19); selected in `tryFormTCAndAdvance` (`timeout.go:788`) |
| **TC formed ⇒ lock raised** | `tryFormTCAndAdvance` — `timeout.go:815` (`UpdateLockedQC(&tc.HighQC)`) |
| **NewView carries TC** | `NewViewMsg{TimeoutCert}` constructed in `tryFormTCAndAdvance` — `timeout.go:849-853` |
| **Replicas update locked_qc on NewView** | `processNewView` — `timeout.go:626`, lock raised at `timeout.go:674` after verifying the TC and its embedded high_qc |
| **Existing test** | `TestByzantine_ViewChangeUsesHighestHighQC` — `byzantine_test.go:483` |

The flow (`tryFormTCAndAdvance`, `timeout.go:788`):

1. `BuildTC` walks all collected timeout messages, picks the highest valid
   `high_qc`, and verifies it.
2. `e.roundState.UpdateLockedQC(&tc.HighQC)` installs that QC as this
   node's lock (every node that forms the TC, not only the next leader).
3. Every node holding the TC advances locally to the next view
   (`advanceToView`); view progress never depends on the next leader being
   alive. Only the next-view leader additionally signs a
   `NewViewSigningMessage` and broadcasts
   `NewViewMsg{View: nextView, TimeoutCert: *tc, ...}`, and only after its
   entry into that view is durable (G5).
4. Replicas in `processNewView` check that
   `viewAfterTC(nv.TimeoutCert.View) == nv.View` (`timeout.go:659`),
   re-verify the TC and the embedded `high_qc`, and call
   `UpdateLockedQC(&nv.TimeoutCert.HighQC)` themselves.

When the new leader subsequently calls `onBlockReady`, the proposal's
`justify_qc` is built from `e.roundState.LockedQC().Clone()`
(`proposal.go:188`), which has just been updated to the highest `high_qc`.
`onBlockReady` also refuses to propose a block whose parent is not the
justify block (see the comment block at `proposal.go:44-70`). SR4 holds.

### SR5 — Quorum

> Paper: `n = 3f + 1`, `quorum = 2f + 1`. Implementation: `quorum = n − f`.

| Field | Value |
|-------|-------|
| **Implementation** | `ValidatorSet.QuorumSize` — `validator.go:68` (`q = n - f`) |
| **Storage of f** | `ValidatorSet.faultTolerance` (`uint32`) — `validator.go:35`; set by `NewValidatorSet` — `validator.go:40` |
| **Quorum check sites** | `processVote` — `voting.go:158`; `tryFormPrepareQC` — `voting.go:234`; `processCommitVote` — `voting.go:453`; `tryFormCommitQC` — `voting.go:519`; `processTimeout` — `timeout.go:262`; `onTimeout` re-check — `timeout.go:116`; `processDecide` — `timeout.go:697`, `timeout.go:769`; `verifyAggregateSignature` — `quorum.go:555`; collectors/TC at `quorum.go:105, 404, 508` |
| **Existing tests** | `chaos_test.go` runs multi-node sets; `TestByzantine_QuorumBoundary` — `byzantine_test.go:430` |

```go
// validator.go:68
func (vs *ValidatorSet) QuorumSize() int {
    n := len(vs.validators)
    f := int(vs.faultTolerance)
    q := n - f
    if q < 1 {
        return 1 // degenerate/empty set: never satisfied by zero votes
    }
    return q
}
```

**Note:** `q = n − f` equals the paper's `2f + 1` only when `n = 3f + 1`.
For any larger set `n > 3f + 1`, `2f + 1` is too small: two quorums of size
`q` intersect in at least `2q − n` validators, and safety needs that
intersection to exceed `f`, i.e. `q ≥ (n + f + 1) / 2`. `q = n − f` meets
this for every `n ≥ 3f + 1`. Example: `n = 8, f = 2` gives `q = 6`, whereas
`2f + 1 = 5` would let two conflicting quorums intersect in only `f = 2`
validators. N42 stores `f` directly (set by the caller of `NewValidatorSet`,
documented as `f = (n−1)/3`) rather than deriving it from `n`.

**Profile 1** (the production mixed-production standard) is `n = 5, f = 1,
q = 4`; `2f + 1 = 3` would be unsafe there (two size-3 quorums of 5 can
intersect in a single, possibly Byzantine, validator). On profile 1 a
certificate's signer bitmap must additionally be exactly the width of the
fixed genesis set (`profile1CertError`, `engine_profile1.go:150`).

### SR6 — Justify QC

> Any QC must contain ≥ q valid signatures (q = n − f, see SR5), and each signed message must match `(view, block_hash)`.

| Field | Value |
|-------|-------|
| **Aggregate-signature verification** | `verifyAggregateSignature` — `quorum.go:551` (bitmap width, signer count ≥ `QuorumSize()`, aggregate verify) |
| **PrepareQC domain** | `VerifyQC` — `quorum.go:477` (uses `SigningMessage(view, blockHash)`) |
| **CommitQC domain** | `VerifyCommitQC` — `quorum.go:483` (uses `CommitSigningMessage(view, blockHash)`) |
| **Cross-domain verifier** | `VerifyQCAnyDomain` — `quorum.go:490` (QCs whose origin domain is unknown, e.g. embedded in timeout messages) |
| **Engine wrappers** | `verifyQCWithSet` (`interop_v4.go:132`), `verifyCommitQCWithSet` (`interop_v4.go:139`), `verifyQCAnyDomainWithSet` (`interop_v4.go:150`): choose the signing domain (H2-v4 chain-bound identity when enabled, else the legacy domains) and apply the profile-1 pre-check; `verifyEmbeddedQC` (`engine.go:1978`): genesis exempt, any domain, set resolved by `resolveQCValidatorSet` (`engine.go:1235`) |
| **Per-vote BLS check** | `batchVerifyVotes` — `voting.go:577` (with individual fallback on batch failure) |
| **Call sites** | Proposal justify `proposal.go:293`; piggybacked PrepareQC `proposal.go:324`; PrepareQC handler `proposal.go:715` (`processPrepareQC`); Decide handler `processDecide` (`timeout.go:689`); timeout's embedded QC `timeout.go:241`; NewView TC high_qc `processNewView`; `tryQCViewJump` (`engine.go:1906`) |
| **Existing tests** | `TestByzantine_ForgedQCInsufficientSigners` (`byzantine_test.go:349`), `TestByzantine_ForgedQCWrongDomain` (`byzantine_test.go:390`) |

The legacy signing messages bind the signature to `(view, block_hash)`:

```go
// quorum.go:477-488
func VerifyQC(qc *QuorumCertificate, vs *ValidatorSet) error {
    msg := SigningMessage(qc.View, qc.BlockHash)
    return verifyAggregateSignature(qc, vs, msg, "QC")
}
func VerifyCommitQC(qc *QuorumCertificate, vs *ValidatorSet) error {
    msg := CommitSigningMessage(qc.View, qc.BlockHash)
    return verifyAggregateSignature(qc, vs, msg, "CommitQC")
}
```

When the H2-v4 identity is enabled (always on profile 1; a profile-1 engine
without it verifies nothing, `ErrProfile1Domain`), the engine uses the
chain-bound messages of `interop_v4.go:28-61` instead, through
`e.voteSigningMessage` / `e.commitSigningMessage` (`interop_v4.go:96, 103`).

### SR7 — Single Broadcast (no extra Key phase)

> The leader broadcasts the proposal once, with `justify_qc` included. There is no separate "Key" phase as in HotStuff v1.

| Field | Value |
|-------|-------|
| **Proposal carries justify_qc** | `Proposal{... JustifyQC: justifyQC, ...}` — `proposal.go:188` |
| **Single broadcast** | `onBlockReady` (`proposal.go:21`) emits one proposal `OutputBroadcast` (`proposal.go:211`) |
| **No "Key" message type** | `types.go` defines `MsgProposal`, `MsgVote`, `MsgPrepareQC`, `MsgCommitVote`, `MsgDecide`, `MsgTimeout`, `MsgNewView`. There is no `MsgKey` or analogous third-phase message |
| **Spec note** | Structural property of the message types |

The implementation also piggybacks the *previous* view's PrepareQC on
the new proposal (`proposal.go:191`) — a chained-mode optimization that does
not affect SR7 (the single broadcast still carries everything).

### SR8 — Equivocation Detection

> A validator that signs two different blocks in the same view is faulty.

| Field | Value |
|-------|-------|
| **Per-view per-validator tracker (Round 1)** | `equivocationTracker map[ValidatorIndex]types.Hash` — checked in `processVote` `voting.go:72`, populated `voting.go:113-121` and in `flushPrepareVotes` `voting.go:208` |
| **Per-view per-validator tracker (Round 2)** | `commitEquivocationTracker` — checked in `processCommitVote` `voting.go:385`, populated `voting.go:419-427` and `voting.go:493` |
| **Detection action** | Log a warning + emit `OutputEquivocationDetected` with both hashes (`voting.go:83`, `voting.go:396`); the conflicting vote is not counted |
| **Evidence/slashing hook** | `service.go:1091` handles `OutputEquivocationDetected` (metric + `DefaultEquivocationStore.RecordOutput`, `equivocation_store.go`); persisted records via `SaveEquivocationEvidence` (`persistence.go:678`); `SlashingExecutor` (`slashing.go:83`) consumes them |
| **Proposal equivocation** | a second different proposal signed by the view's leader is refused as evidence — `observeProposal` (`proposal_equivocation.go`), called at `proposal.go:287` |
| **Existing tests** | `TestEquivocationDetection` (`hotstuff_test.go:1259`), `TestByzantine_CommitEquivocationDetected` (`byzantine_test.go:165`) |

The trackers are reset per view in `advanceToView` (`engine.go:1479-1480`).
SR8 is enforced both for prepare votes (Round 1) and for commit votes
(Round 2), matching the paper's notion that equivocation in *either* phase
makes a validator faulty.

### SR9 — Single Vote per (view, round)

> Each validator casts at most one vote per (view, round).

| Field | Value |
|-------|-------|
| **Round 1 tracking** | `RoundState.HasVotedInView` / `RecordVote` — `round_state.go:122`, `round_state.go:127` |
| **Round 1 enforcement** | `processProposal` — `proposal.go:349`; every Round 1 cast path re-checks `HasVotedInView` (`tryHeaderVote` `proposal.go:435`, `tryDeferredVote` `proposal.go:468`, `onBlockImportedAt` `proposal.go:991`); the vote is journalled (`journalPrepareVote`, `engine.go:553`) before it is sent |
| **Round 2 tracking** | `RoundState.HasCommitVotedInView` / `RecordCommitVoteHash` — `round_state.go:144`, `round_state.go:153` |
| **Round 2 enforcement** | `processPrepareQC` — `proposal.go:720` (follower); `castLeaderSelfCommitVote` — `voting.go:340` (leader self vote); journalled by `journalCommitVote` before send |
| **Collector-level dedup** | `VoteCollector.AddVote` — `quorum.go:46` (`DuplicateVoteError`, `quorum.go:48`) |
| **Equivocation tracker** | Same as SR8 — same-view conflicting votes are dropped |
| **Existing tests** | `TestByzantine_DoubleVoteSuppressed` (`byzantine_test.go:57`), `TestByzantine_DoubleCommitVoteSuppressed` (`byzantine_test.go:113`) |

The commitment is recorded and made durable *before* the vote leaves the
node (`journalPrepareVote` / `journalCommitVote`), so an emit failure or a
crash cannot leave the validator in a "voted-but-not-recorded" state and
re-attempt; a failed journal write makes the validator abstain.

---

## §2 Liveness

The paper relies on the *responsiveness* property: a correct leader can
drive the protocol forward at network speed, and view-change is triggered
when a faulty leader stalls. The implementation realizes this with an
adaptive pacemaker and a tenure-based leader schedule.

| Concern | Implementation |
|---------|----------------|
| **Leader selection** | `LeaderForViewWithTenure(view, vs, tenure)` — `validator.go:220`: `leader = (view / max(tenure, 1)) % n`. The engine resolves it through `ConsensusEngine.LeaderForView` (`engine.go:1028`) with its immutable chain rule `e.leaderTenure` (`engine.go:264`); the package-level `LeaderForView` (`validator.go:214`) is the tenure-1 case, i.e. plain round-robin `view mod n` |
| **Leader tenure** | A validator leads `tenure` consecutive views before the schedule moves to the next one. The default `leaderTenure` is 1 (`validator.go:161`, overridable by `N42_HOTSTUFF_LEADER_TENURE`, bench use); `LeaderTenure()` (`validator.go:210`). Tenure is a chain rule independent of validator-set epoch changes and must be identical across the network |
| **Rotate-on-timeout** | `ViewAfterTimeout` — `validator.go:259`, via `ConsensusEngine.viewAfterTC` (`engine.go:1051`). Without rotation (or with tenure ≤ 1) a TC for `tcView` leads to `tcView + 1` (classic view change). With rotation the next view is the first view of the *next* tenure window, `(tcView/tenure + 1) * tenure`, so a timed-out leader forfeits the rest of its tenure and the next validator leads a fresh full tenure. The jump is clamped to the first epoch boundary above `tcView` when epochs are enabled, and a TC for the maximal view is invalid (AM34, `certViewValid`, `validator.go:233`). Activation: `SetRotateOnTimeout` (`engine.go:1042`), chainspec `hotstuff.rotateOnTimeoutView` (`rotateOnTimeoutSetting`), always on from view 0 on profile 1 (`rotateOnTimeoutFor`) |
| **Where `viewAfterTC` is used** | `onTimeout` re-check (`timeout.go:117`), `processTimeout` (`timeout.go:263`), `processNewView` check (`timeout.go:659`), embedded-TC adoption (`engine.go:1873`) |
| **Pacemaker timeout** | `pacemaker.go` (`effectiveBaseTimeout`, `pacemaker.go:114`; exponential backoff in `consecutiveTimeouts`); `RoundState.Timeout` — `round_state.go:198` |
| **Backoff reset on commit** | `RoundState.Commit` — `round_state.go:108` (`consecutiveTimeouts = 0`); also `tryQCViewJump` (`engine.go:1954`). A TC never resets it (AM33) |
| **Future-view timeout fast-forward** | `handleFutureViewTimeout` — `timeout.go:491` (f+1 distinct valid future timeouts, bounded window) |
| **NewView aggregation** | `tryFormTCAndAdvance` — `timeout.go:788` |
| **Late-QC adoption** | Certificates carried by stale or refused messages still raise the lock (G2), so a lock held by only some nodes spreads without a vote |

A liveness corner case: if a validator already in `PhaseTimedOut` re-fires
its timeout, `sendTimeout` (`timeout.go:54`, re-broadcast branch) re-sends
the timeout message and re-checks the collector for a fresh quorum
(`timeout.go:112-120`). This handles late arrivals after a pacemaker tick.

---

## §3 Differences from the paper

The implementation makes engineering choices the paper does not specify.
None of them weaken safety; some change the *liveness* trade-offs.

1. **BLS aggregate signatures** instead of (paper's) generic threshold
   signatures. `voting.go` uses `crypto/bls/blst` for both single and
   aggregate verification. Aggregate verification key is built per-QC
   from the `Signers` bitmap (`verifyAggregateSignature`, `quorum.go:551`).

2. **Quorum is `n − f`**, not `2f + 1` (SR5); identical only for
   `n = 3f + 1`.

3. **Leader tenure and rotate-on-timeout** (§2) replace the paper's
   one-view-per-leader rotation: the leader is `(view / tenure) % n`, and a
   timeout may skip to the next tenure window.

4. **Batch BLS verification** with `batchVerifyThreshold = 4`
   (`voting.go:25`). Below 4 buffered votes, individual verification is
   used because the batch overhead outweighs the win on small sets. On
   batch-verify failure the implementation falls back to individual
   verification to isolate the bad signature (`batchVerifyVotes`,
   `voting.go:577`).

5. **Votes are not optimistic.** Earlier versions voted right after
   structural validation, before executing the block. They no longer do:
   - Round 1 (`processProposal`, `proposal.go:380-424` (block-import branch `proposal.go:399`)): vote only once the
     block is imported locally (import-gated), or, in two-phase mode, once
     the block header is known and extends its justify block
     (`tryHeaderVote`, `proposal.go:429`) or the block was checked and its
     parent imported (`tryDeferredVote`, `proposal.go:466`). Each cast path
     runs the extends rule (`extendsJustify`, `proposal.go:908`), the G4
     lock re-check (`deferredVoteSafe`), the E7a timeout rule and the
     journal write.
   - Round 2: the CommitVote is the execution attestation. In two-phase
     mode `processPrepareQC` parks the PrepareQC in `pendingCommitQC`
     (`proposal.go:739`) until `commitVoteAttested` (`proposal.go:562`) holds:
     the block is imported or deferred-attested (`deferredAttested`,
     `proposal.go:542`); on profile 1 it must be imported **and durable**
     (`importedBlocks[h] && !notDurable[h]`, AM35). The held vote is
     released by `castHeldCommitVoteIfAttested` (`proposal.go:574`) from the
     import/check events (`onBlockImportedAt`, `proposal.go:938`).
   - Profile 1 additionally disables the import-only and header-only Round 1
     shortcuts (`proposal.go:399, 432`): Round 1 goes only through
     `tryDeferredVote`, which requires the positively known parent, the
     AM38 item 6 header-view range (`profile1HeaderViewInRange`,
     `engine_profile1.go:92`; justify.view < header.view ≤ view) and the
     vote-time header check (`VoteGateHeaderCheck`,
     `vote_gate_profile1.go:60`). A CommitQC therefore proves a quorum
     holds the block, not only its hash. Data availability of the tx root
     is tracked via `pendingTxRoots` (`proposal.go:335`, Baby Raptr).
   - Votes are write-ahead journalled (`journalPrepareVote`,
     `journalCommitVote`) and abstained on journal failure (§4).

6. **Piggybacked PrepareQC** in chained mode (build `proposal.go:191`,
   process `proposal.go:322-329`). A leader may attach the previous view's
   PrepareQC alongside its own `justify_qc`, allowing replicas to advance
   their lock by an extra view in a single message. The piggybacked QC is
   verified independently and, on failure, simply ignored — it is an
   optimization, not a safety dependency.

7. **Dual signing-message domains** (`SigningMessage` vs
   `CommitSigningMessage`, or the H2-v4 equivalents) for Round 1 vs
   Round 2. This is a domain-separation hardening: even if an adversary
   tricked a validator into signing the wrong round's message, the
   signature would not validate as the other round's QC.
   `VerifyQCAnyDomain` (`quorum.go:490`) and `verifyQCAnyDomainWithSet`
   (`interop_v4.go:150`) try both domains for QCs whose origin is ambiguous
   (timeout-embedded, NewView-embedded or proposal-justify QCs, any of which
   can be a CommitQC the sender adopted from a Decide). Carrier-specific
   checks use a single domain: Decide ⇒ commit domain, PrepareQC message ⇒
   vote domain (`tryQCViewJump`, `engine.go:1906`).

8. **No explicit "Key" message type**: HotStuff-2 has only two phases; the
   N42 message vocabulary in `types.go` reflects that — there is no
   message type beyond Proposal / Vote / PrepareQC / CommitVote / Decide /
   Timeout / NewView.

9. **Tail-fork detection** (`proposal.go:313-319`): a warning when a new
   leader proposes with a `justify_qc` that skips a view where we have a
   newer QC. This is monitoring, not enforcement; the paper does not
   require it. It does not reject the proposal — that would weaken
   liveness — but it logs for operator visibility.

10. **Adaptive pacemaker**: exponential backoff via `consecutiveTimeouts`,
    reset on every successful commit (`round_state.go:100-109`). The paper
    only requires *eventual* synchrony; the adaptive scheme tightens the
    timeout bound on healthy networks.

11. **Any node forms the TC and advances** (`tryFormTCAndAdvance`): the
    paper has the next leader collect timeouts; here view progress does not
    depend on the next leader being alive, and the TC also travels as
    SyncInfo (`HighestTC`) on later votes and timeouts.

12. **Single binary, multiple network paths**: GossipSub + Rotor relay
    (`rotor.go`) for proposal dissemination. The paper assumes an
    abstract broadcast primitive; the implementation provides a
    single-hop relay overlay (`SelectRelays`, `rotor.go:148`) deterministic
    from the view number, with GossipSub fallback. This is a network-layer
    choice, orthogonal to the consensus rules above.

13. **Profile-1 rules** (`engine_profile1.go`, `vote_gate_profile1.go`,
    `vote_floor.go`): fixed genesis validator set and fail-closed
    certificate checks (`profile1CertError`), strict TC building, the
    durable-import Round 2 gate, per-view entry journalling (G5) and a
    vote floor / production refusal (`productionRefusedLocked`,
    `vote_floor.go:90`).

---

## §4 Crash recovery

`RoundStateFromSnapshot` (`round_state.go:54`) restores `currentView`,
`lockedQC`, `lastCommittedQC`, and `consecutiveTimeouts`. The v2
persistence record (`ConsensusState`, `persistence.go:48`; decoder
`decodeConsensusStateV2`, `persistence.go:301`) also stores both rounds'
`(view, block_hash)` vote commitments and `HighestTimeoutView`. Each vote
and Timeout is journalled before release to the network
(`journalPrepareVote`/`journalCommitVote`/`journalTimeout`, `engine.go:553,
590, 534`), and recovery reinstates those commitments before processing
messages (`LoadConsensusState`, `persistence.go:269`). `mergeMonotonic`
(`persistence.go:166`, `mergeConsensusStates` `persistence.go:179`,
`mergeVoteCommitment` `persistence.go:227`, `mergeQCMonotonic`
`persistence.go:246`) rejects conflicting non-zero hashes at the same view
and independently preserves the highest locked/committed QCs, so delayed
snapshots cannot reopen an SR9 vote or lock regression window. On profile 1
the entered view is also journalled (`journalViewEntry`, `engine.go:505`).

Lock raises from adopted certificates (G2) are deliberately not journalled:
adopting a QC only narrows what the node will vote for, commit safety rests
on the full lock written with each commit vote, and the next snapshot
persists the raised lock.

---

## §5 v1.3.1 liveness and hygiene fixes (G1-G5)

### G1 — Leader's own CommitVote passes the Round-2 gate

On profile 1 the leader's own CommitVote passes the same Round-2 gate as
a follower's: `commitVoteAttested` (block imported AND durable,
`proposal.go:562`). In `tryFormPrepareQC` (`voting.go:223`), when
`twoPhaseVote && profile1() && !commitVoteAttested(blockHash)`
(`voting.go:267`), the leader still broadcasts the PrepareQC (so followers
can vote) but parks its own vote in `pendingCommitQC` (`voting.go:284`)
instead of journalling and counting it. `castHeldCommitVoteIfAttested`
(`proposal.go:574`) releases it once the block is attested, through
`castLeaderSelfCommitVote` (`voting.go:340`), which journals first
(`journalCommitVote`), checks `HasCommitVotedInView` so the vote is added to
the commit collector at most once, then calls `tryFormCommitQC`.

Motivation: a sealed block whose write failed (`ErrStaleSeal`) and that is
re-proposed in a later view must not be certified by a leader that does not
hold it durably. Test: `TestV131LeaderCommitVoteWaitsForDurableImport`
(`v131_leader_commit_vote_test.go:70`).

### G2 — Verified QCs above the lock raise it (AM38 item 1)

Every VERIFIED QC above the lock raises it through the monotonic
`UpdateLockedQC`; no vote is cast, and verification runs only when
`qc.view > lock.view`. Helpers (`timeout.go`): `adoptVerifiedQC` (`:370`,
caller already verified), `adoptEmbeddedQC` (`:385`, verifies in either
domain), `adoptPrepareDomainQC` (`:399`, vote domain only),
`adoptLateMessageQC` (`:414`), `dropHeldCommitQC` (`:432`),
`adoptLateDecideQC` (`:763`), `adoptLateNewViewQC` (`:783`); the older
`adoptTimeoutHighQC` (`:353`) and `adoptLateTimeoutHighQC` (`:457`) follow
the same rule. Paths:

- (a) a PrepareQC refused by E7a (a Timeout was already sent for the view):
  `processPrepareQC`, `proposal.go:728`.
- (b) a held PrepareQC dropped at timeout or view change: `dropHeldCommitQC`
  from `timeout.go:146`, `timeout.go:600`, `engine.go:1455` and the stale
  case `proposal.go:583`.
- (c) a late Decide's CommitQC: `processDecide` → `adoptLateDecideQC`
  (`timeout.go:693`).
- (d) a late NewView's TC high QC: `processNewView` → `adoptLateNewViewQC`
  (`timeout.go:633`).
- (e) late PrepareQC, late proposal justify and piggybacked PrepareQC:
  `adoptLateMessageQC`, called for messages of an already-left view
  (`engine.go:1681`).
- (f) the high QC of a Timeout whose sender signature fails: the timeout is
  not counted, the self-authenticating QC is adopted
  (`timeout.go:255`, `timeout.go:467`, and `timeout.go:505` for a future
  view).

The justify of a proposal refused under AM38 item 6 (header-view range) was
already adopted by `processProposal` (`proposal.go:320`) before the vote
gate. `tryQCViewJump` (`engine.go:1906`) now verifies a Decide in the commit
domain, a PrepareQC message in the vote domain, and any other carried QC in
either domain (`engine.go:1925-1932`); verifying a proposal/timeout/NewView
QC in the vote domain only used to drop a valid commit-domain QC and the
jump with it. Tests: `v131_adopt_qc_test.go` (`TestV131G2*`).

### G3 — First justify of a view is kept

`processProposal` keeps the FIRST justify accepted for a view
(`pendingJustifyBlocks`/`pendingJustifyViews`, `engine.go:187, 191`,
recorded at `proposal.go:369-373`). A relayed repeat of the same signed
proposal (same view and block) is a no-op (`proposal.go:364-367`): the
proposal signature covers view and block only, so a repeat may carry a
different justify and must not overwrite what the extends rule and the AM38
item 6 range check were evaluated against. Test:
`TestV131RepeatProposalKeepsFirstJustify` (`v131_repeat_proposal_test.go:14`).

### G4 — Held Round-1 vote re-checks the current lock

A held Round-1 vote re-runs `IsSafeToVote` against the CURRENT lock at cast
time: `deferredVoteSafe` (`proposal.go:513`), called from `tryHeaderVote`
(`proposal.go:449`), `tryDeferredVote` (`proposal.go:494`), the import-gated
path in `onBlockImportedAt` (`proposal.go:995`) and `tryStandingVote`
(`timeout.go:947`). `processProposal` checked SR1 at arrival, but a QC
adopted since (timeout high QC, late Decide, NewView) may have moved the
lock above the proposal's justify. A refused vote increments
`hotstuff_votes_refused_total{reason="lock_moved",round="prepare"}`
(`proposal.go:524`, once per view) and logs a warning. Test:
`TestV131HeldPrepareVoteRechecksLock` (`v131_held_vote_safety_test.go:15`).

v1.3.1c (AM44 item 3): the cast-time check is the rank rule plus the classic
safe extends clause — vote if `justify.view >= lock.view` OR the proposed
block extends the lock block, decided by hash links only (the block itself,
its justify block, or an ancestor through `importedParents`); unknown
ancestry falls back to the rank rule, and a profile-1 engine without a
recorded justify refuses. `processProposal` keeps the rank rule alone, as in
the paper (coordinator ruling 2026-11-30: no change there). Tests:
`TestV131G4LockOnVotedBlockStillVotes`,
`TestV131G4PrepareQCBeforeImportStillVotesOnce`,
`TestV131G4LockOnAncestorStillVotes`, `TestV131G4LockOnConflictingBlockDrops`,
`TestV131G4UnknownAncestryBelowLockRefuses`.

### G5 — NewView only after the view entry is durable (AM38 item 9)

`tryFormTCAndAdvance` (`timeout.go:788`) sends the new leader's NewView only
after `advanceToView` has journalled the view entry (`journalViewEntry`,
`engine.go:505`, called from `advanceToView` at `engine.go:1518`) and
`viewEntryDurable(nextView)` (`engine.go:522`) holds (`timeout.go:845`).
A failed entry journal sends no NewView and logs "NOT SENDING NEWVIEW"; the
TC still travels as SyncInfo on later votes and timeouts. Tests:
`TestV131NewViewAfterViewEntryJournal`,
`TestV131NoNewViewWhenViewEntryJournalFails`
(`v131_newview_journal_test.go:60, 75`).

---

## §6 Open items

1. **Formal Byzantine-test coverage.** Existing `chaos_test.go` covers
   happy-path multi-node consensus. `byzantine_test.go` extends it with
   per-SR scenario tests: `TestByzantine_LockMonotonic`,
   `TestByzantine_DoubleVoteSuppressed`,
   `TestByzantine_DoubleCommitVoteSuppressed`,
   `TestByzantine_CommitEquivocationDetected`,
   `TestByzantine_ForgedQCInsufficientSigners`,
   `TestByzantine_ForgedQCWrongDomain`, `TestByzantine_QuorumBoundary`,
   `TestByzantine_ViewChangeUsesHighestHighQC`,
   `TestByzantine_NetworkPartition`. SR1 + SR8 Round 1 are covered by
   `TestRejectSafetyViolation` and `TestEquivocationDetection` in
   `hotstuff_test.go`. The v1.3.1 fixes have their own `v131_*_test.go`
   files and the AM38 items `am38_*_test.go`.

2. **External audit** of the BLS aggregation path (`crypto/bls/blst`) and
   the domain-separation tags. These are correctness-critical and not
   covered by paper-level proofs.

# Floor entry: entering the operator vote floor directly (design note, 2026-12-18, PROTOTYPE)

Status: prototype behind `--consensus.floor-entry`, default `off`. Nothing changes unless the switch is
set. The coordinator decides about every use.

Code: `internal/consensus/hotstuff/floor_entry.go` (engine), `service.go` `applyFloorEntry` (start path),
`cmd/n42/cmd.go` / `conf/node_config.go` / `internal/node/node.go` (switch).
Tests: `floor_entry_test.go` (unit), `floor_entry_fleet_test.go` (seven-member in-process fleet).

## 1. Problem

At the cutover the validators start with an operator vote floor F (`--consensus.vote-floor`, AM43 rule 7)
far above the chain's view: F = 14,744,488 against a current view of 14,741,721. Below F a member signs
only Timeouts. The fleet climbs by TCs. `ViewAfterTimeout` moves at most one tenure window per TC
(W = (x/8+1)*8) and only to the boundary at an epoch boundary (B = ((x-1)/200+1)*200+1). The view timer
backs off to the maximum. Measured on N7: about 60 s per TC. For these numbers the walk is **361 TCs**
(computed with the VAT rule; the first commit is at 14,744,496 = VAT(F)). That is about 6 hours.

The 6 hours come from our own construction: one TC per tenure window, and the AM33 back-off up to
60 s. The paper does not ask for either. Its timers inside an epoch are fixed (section 9).

Production context: an R5 rebuild sets the floor about 20 views above the network, so that walk takes
seconds. The large gap comes only from rehearsals that signed with the live keys on other data.

## 2. The switch

`--consensus.floor-entry`, three values:

| value | behaviour |
|---|---|
| `off` (default) | today: walk to F by TCs, with back-off |
| `direct` | floor entry: at start, enter E = FloorEntryView(F) without a certificate |
| `fixed-base` | fallback: keep the TC walk, but while view <= E (E = FloorEntryView(F), F the operator floor of this start; E is the last walk view) the view timer is the base timeout (c = 0 for the timer only; c itself is still counted and journalled). A journalled or view-report floor alone never switches the back-off off. Applied on the production arm paths: `resetPacemakerOnEntry` -> `armAnchored` on every view entry; `rearmBase` after the node's own Timeout is the base in every mode |

### 2.1 Direct entry (`EnterOperatorFloor`)

With F the operator floor of **this** start, and E = FloorEntryView(F):

1. Refuse, failing the start, in any of these cases (S1: `direct` is structurally cutover-only, not
   only by the launcher):
   - `ErrFloorEntryNoJournal` (service): no consensus record, or one marked as abstaining (a start
     without a record wrote it), and not a CP1 snapshot start. Such a
     member recovers far below the network, where the gap rule below would not catch it. Prep members
     never start this way: the N7 launcher's `init` copies the source `chaindata/mdbx.dat`, and
     t-final-nowit carries the record (view 14,741,721, `nowit/hsinspect-nowit.txt`). A journal-less
     CP1 start is refused with `ErrFloorEntryAbstaining`: the member waits for a commit above F.
   - `ErrFloorEntryStarted`: the engine already handled an event, timer expiry, announce, view report
     (built, adopted, or setting the floor), view certificate or seal reservation. The entry runs only
     at recovery. The miner starts before the HotStuff service, so a seal reservation during
     `recoverState` would fail a direct start with this error; that is the safe direction, and it is
     unlikely because HotStuff sealing is leader-driven after the downloader finishes.
   - `ErrFloorEntryPast`: the member is already at or past E.
   - `ErrFloorEntryRepeat` (one-shot): the journal already holds a floor >= F. A second start with the
     same (or a lower) F, after a direct entry or after an `off` start that journalled F, is refused;
     the operator removes `--consensus.floor-entry`.
   - `ErrFloorEntryGap`: E - view < `FloorEntryMinGap` = 200 views (one chain-94 epoch). An R5 rebuild
     floor is about 20 views above the network and must keep the TC walk (it takes seconds there, and
     a quorum with one member down needs the Timeouts below the floor, the mxb3 Q4 stall). The cutover
     gap is about 2,767 views. A `direct` left in a unit file or config therefore fails the next R5
     start instead of jumping.
   - `ErrFloorEntryEpoch`: the validator set at E is not known exactly (section 7).
2. Raise the vote floor to E. E >= F, so no vote, CommitVote or proposal happens at E either. The node
   only times out there.
3. Reset c. The entry is a fresh start, and the first timer at E is the base timeout, as after a
   restart.
4. `advanceToView(E)`. The epochs of a fixed set are carried forward, and the view timer is armed.
5. Persist. Production order: at recovery the engine has no vote journal yet (`voteJournal` is nil
   during `recoverState`), so the view moves in memory first (steps 2-4), and then
   `Service.applyFloorEntry` writes the record (view E, floor E) to the main store. `Start` then copies
   it to a separate vote store (`seedVoteStore`), installs the journal, and only then starts the event
   loop, the timer goroutine and the announce. Nothing is signed in between: `ErrFloorEntryStarted`
   enforces that the engine has handled nothing. The engine's own branch (journal the entry before the
   view moves) runs only when a journal is already installed, which is the case in tests, not in
   production.

No certificate is formed or kept. The lock, the committed QC, the vote record and the entry
certificates stay as they were. All of them are monotone.

### 2.2 Choice of E

E is the smallest view >= F that a timeout certificate can enter: some VAT(x) with x < E. With rotation
on (tenure t > 1) these are the window starts (multiples of t) and the epoch boundaries k*L + 1, where
the VAT clamp lands. Without rotation, or at tenure 1, every view qualifies and E = F. An operator picks
F as a multiple of 8, so E = F. For the cutover, F = 14,744,488 = 8 x 1,843,061, the next boundary is
14,744,601, and E = F. If F were 401 (a boundary), E = 401. If F were 402, E = 408. If F were 395,
E = 400. `TestFloorEntryViewRule` sweeps five epochs and checks both directions: E is enterable, and
nothing in [F, E) is.

Why a VAT image: E is then a view the fleet could have reached by an ordinary TC chain. VAT(E) is the
next window start, or the next boundary, exactly as after any TC, and every member computes the same E
from the same F.

## 3. Question 1: what moves the view, and what would reject a Timeout or TC at E

Code that moves the view (all through `advanceToView`):

- `adoptQC` / `enterAdopted` (`adoption.go`, AM48 1.2/1.3). It is fed by: a formed TC
  (`tryFormTCAndAdvance`), a NewView (`processNewView`), a piggybacked HighTC (`processEmbeddedTC` ->
  `syncInfoTCJump`), a Decide (`processDecide`), a QC view jump (`tryQCViewJump`, beyond the 50-view
  window), a timeout's HighQC (`adoptTimeoutHighQC`), and view reports (`AdoptViewReport`).
- The weak-sync join (`handleFutureViewTimeout`): f+1 verified future Timeouts within
  `FutureViewWindow` = 50. On profile 1 it needs a JC formed from them (`formJoinCertLocked`).
- Restart: `RestoreState`, the AM48 1.5b plan, `raiseCP1StartView`.
- New: `EnterOperatorFloor` (start only, operator floor only).

What a receiver checks on a Timeout(E) (gov5, `processTimeoutWith` / `handleFutureViewTimeout`):

- the view is valid (not 2^64-1, AM34);
- the sender is a member, and the signature verifies over the H2-v4 timeout message of E (batch-verified
  at TC time for current-view timeouts);
- the embedded HighQC verifies in either domain;
- a future Timeout is counted only if E <= current + 50. Beyond that, the AM42 receiver does not even
  keep it (`consensus_msg.go`, `keepable`).

What a receiver checks on TC(E) (`verifySyncInfoTC`, `verifyTCWithSet`, `adoptQC`):

- the aggregate verifies against the set for E (the fixed set on profile 1), with a full-length signer
  bitmap (`profile1CertError`);
- the HighQC verifies;
- the carrier verifies (`verifyTCCarrier`);
- for a NewView: VAT(tc.view) == nv.view.

There is **no distance bound**, and **nothing asks whether the signers held an entry certificate for
E**.

No gov5 receiver rejects a Timeout or TC at E from a member that holds no certificate for E. The entry
QC/TC/JC fields (V14-1) are sender-side bookkeeping. The V14-1 invariant is "a QC, TC or JC with
enter() >= w for every view w this node may have signed in, the vote floor included". Only the node
itself checks it, before every view report. A floor-entered member has floor E and no certificate that
enters E, so **every** floor-entered member, restarted or not, withholds its V14-1 view reports from the
entry until it holds TC(E). Then enter() = VAT(E) > E. Its signing is not affected. AM46 anchored timers depend on wall-clock slots and the parent header time,
never on how the view was entered.

### 3.1 Rules a peer must accept (cross-client)

For a fleet where some members floor-entered:

1. A Timeout(E) from a member whose last certificate is far below E. Accept it as an ordinary
   current-view Timeout: member sender, a valid signature over the H2-v4 timeout message of E, a HighQC
   that verifies. Do not require the sender's HighQC or HighTC to "lead to" E.
2. TC(E) aggregated from such Timeouts. Accept it like any TC: a valid aggregate, a full signer bitmap
   for the fixed set, a valid HighQC. Enter max(VAT(E), HighQC.view + 1) with **no distance bound**
   from the local view (AM48 1.3). n42-26 already does this. rs cannot across epochs (see section 7),
   which is why the target shape is gov5-only.
3. A proposal in VAT(E) whose JustifyQC is TC(E)'s HighQC. That QC is the committed chain's lock, far
   below the proposal view. Vote under the normal lock rule. The justify view is far below the proposal
   view, as after any TC.
4. A NewView(VAT(E)) carrying TC(E). Accept it at any distance. NewView and Decide are exempt from the
   future window.
5. A JC of view E-1, built from f+1 Timeouts(E) of floor-entered members, is a valid JC (enter = E).
   A member below joins E on it only within 50 views.

## 4. Question 2: is "Timeouts below the floor" relied on anywhere?

Yes, in one place, and it matters:

- `raiseCP1StartView` (`service.go`) deliberately starts a CP1 member at q + 1, not at its floor:
  "the member's Timeouts for the views between q and its floor are what a quorum with one member down
  needs to leave the live view (mxb3 Q4: starting at floor 248 while the set sat in 240 stalled the
  chain)". A floor-entered member gives up exactly those Timeouts. If the members below E do not form
  2f+1 without it, they cannot leave their view. That is why direct entry requires the **same F on at
  least 2f+1 members** (section 5). It must never be used for a single-member rebuild into a running
  fleet; that is R5's case, where the walk takes seconds anyway.
- AM43 abstention (`StartNoJournalAbstain`, V14-1 view reports): the journal-less member keeps sending
  Timeouts while it collects reports. Floor entry never applies there: no operator floor, so no entry.
- `ReadCP1AnchorView` / `CP1MinFloor` / `CheckCP1OperatorFloor`: these bound the operator floor from
  below (F >= VAT(q + 1)). The check runs before the entry and is unchanged. Entering E >= F keeps it.
- View reports (`BuildViewReport`): a floor-entered member sends none until it holds TC(E) (section 3).
  A member without a consensus record therefore gets no floor from the fleet in that time; it needs an
  operator floor.
- The AM42 start announce and `OnCaughtUp` act on the current view. After an entry that view is E, so
  they announce E.

## 5. Coordinator points

**(1) Members with different floors: who waits for whom.** Members at E wait for TC(E). They never
sign below E again, so they cannot help a lower member's view. A member below E joins only:

- on a verified TC at E: NewView(VAT(E)), HighTC on any Vote, CommitVote or Timeout, or a view_cert or
  view-report reply; any distance;
- on f+1 Timeouts at E, within 50 views, with a JC on profile 1;
- on a later QC (Decide, proposal justify).

So the lower member waits for the higher group, never the reverse. If at least 2f+1 members share E,
they form TC(E) and the rest follow on it. Tests:
`TestFloorEntryFleetLowerFloorConverges/{direct,off}`. Member 6 has F - 400 (switch on, and switch off).
The six others form TC(E), and the NewView of VAT(E) moves member 6 there. It votes in VAT(E) and
commits the same block.

If neither group holds 2f+1, nobody moves (4 at E, 3 below). Recovery: restart the lower members with
the same F. A floor only rises. Lowering a member that is already at E is impossible: its view and floor
are journalled and monotone.

**(2) A mistyped F.**

- *On one member, far ahead.* That member is lost until the fleet reaches its E. It signs nothing
  below it, and the other six still hold a quorum and commit. Recovery path: wait. Nothing is needed
  while the rest hold 2f+1. If they do not, refloor the others to the same high F (they enter it too).
  Never try to bring the lost member down: its record is monotone. Test:
  `TestFloorEntryFleetOneMemberFarAhead` (F + 24 on member 6). The six commit past it, member 6 signs
  nothing below its floor, then votes and commits once they arrive.
- *On all members.* The fleet enters a higher E and leaves a larger view gap. That is harmless:
  - The leader schedule is (view / tenure) mod n, a pure function of the view. No state depends on
    consecutive views.
  - The slot grid (AM46) is wall-clock and parent-time based, not view based.
  - Epochs: the profile-1 set is fixed. `advanceToView` carries it across every boundary in the gap and
    keeps currentEpoch == EpochForView(view).
  - The 200-multiple rule only shapes VAT jumps. E is chosen as a VAT image, so VAT(E) is a normal
    window start or boundary.
  - Block numbers and views are independent (the header carries the view; the justify view may be far
    below it, as after any TC).

  The only cost is the view numbers spent. `TestFloorEntryFleetDirect` jumps 1,004 views across five
  epochs.

**(3) The first proposal after entry** is in VAT(E). Its leader entered on TC(E) (and sent the NewView
carrying it). It extends TC(E)'s HighQC, which is the highest lock among the timeout signers: the lock
from the last committed chain, exactly as after any TC. Checked in `TestFloorEntryFleetDirect`: there is
no proposal below VAT(E), NewView(VAT(E)).TC.view = E, proposal.JustifyQC = TC(E).HighQC, and that QC is
the pre-restart lock.

**(4) Operator path only.** `EnterOperatorFloor` reads `operatorFloor`. Only `SetOperatorVoteFloor`
sets it (`--consensus.vote-floor` in this start, which includes a refloor restart). A journalled floor
(`RestoreVoteFloor`) never enters, nor a V14-1 floor (`SetViewReportFloorFrom`), nor anything a peer
sends. Test: `TestFloorEntryOperatorOnly`. It covers a journalled floor, a view-report floor and a
service restart without the knob. None of them enters; the knob does. `TestFloorEntryNoJournalStart` covers the journal-less refusal, a CP1 start
(refused too, since the member abstains until a commit above F), and a start with a record. `TestFloorEntryPeerTimeoutsInWindow`
sends peer Timeouts inside the 50-view window (view 60 from view 30, operator floor 1008): f senders
move nothing, f + 1 move the node only by the ordinary weak-sync join to their view (60, not E), the
floor stays the operator's, and a direct entry afterwards is refused as started.

**Fleet floors.** `TestFloorEntryFleetDirect` runs three floors: a tenure multiple (E = F), F = 1011
(E = 1016 > F, the floor raised to E), and an epoch boundary F = 1001 (E = F). In each, the signed record
is reset before the restarts, so it covers the restarts, the re-import and the walk: nothing below E
is signed (vote, CommitVote, Timeout, proposal, NewView) or produced (speculative build, rebuild, a
leader view with production allowed), no seal reservation is held below E, and `ProductionRefused`
and `ReserveSealedBlock` refuse E - 1. `TestFloorEntryFleetStallRecovery` runs the runbook's stall
(four members at E, three low with the same F and the switch off: no TC, no commit, and the low
members' re-entry with the same F refused) and its recovery (all seven with F + 200 enter E + 200,
form TC(E + 200) and commit at its VAT image). The real-libp2p test asserts each member's entry line
and its view at E right after its own `Service.Start`.

**(5) Epoch boundaries.** See section 7.

## 6. Coordinator questions A and B

**(A) Prep-only binary, then the pin 3fc75ccb.** The entry adds no field. It writes the existing
`ConsensusState.View` (= E) and `VoteFloor` (= E >= F) through the existing v2 encoder. The pin's
`decodeConsensusStateV2` reads these at the same offsets: magic, fixed header, two length-prefixed QCs,
highest_timeout_view, vote_floor + flags.

- `floor_entry_pin_decoder_test.go` holds the pin's `decodeConsensusStateV2`, copied verbatim (only the
  name differs). `TestFloorEntryPinDecoderSource` re-checks the copy against `git show 3fc75ccb` and
  checks that the helpers it calls (`codec.go`, `join_cert.go` byte-identical, `readLenPrefixed`, the
  record constants) are unchanged since the pin; it skips when the pin commit is not in the local
  repository, and fails instead under `N42_REQUIRE_PIN_SOURCE=1`. The opt-in target `make test-pin-source` runs
  the floor-entry pin tests with it set (it needs the full history); the ordinary test targets do not
  set it. The pin's record constants are parsed
  from its source and compared with the current values.
- `TestFloorEntryRecordPinLayout` decodes the fresh-entry record at the cutover numbers with that copy:
  view = floor = E = 14,744,488, not pending. `TestFloorEntryFleetDirect` decodes node 0's record after
  the walk with it: view past the commit, floor E, lock and committed QC from the walk.
- The pin's merge keeps the max of view and floor, so a pin restart never falls below E.
- Members 0 and 1 restarted on the pin after the walk resume at view >= VAT(E) + commits, floor >= F.

**(B) Export and hand-off do not depend on the walk's TCs.**

- The bundle anchor and q come from commit QCs: `FindAnchor` uses the persisted LastCommittedQC or QCs
  in canonical headers, and `BundleFloorView` uses the anchor QC and header QCs.
- `WriteCP1AnchorView(q)` and `CP1MinFloor(q) = VAT(q + 1)` use that q.
- `n42-consensus-anchor` reports LastCommittedQC and the key's highest signed view, max(last vote,
  last commit vote, highest Timeout, seal reservation). That is the key's own signatures, not TCs.
  After a direct entry the key signed nothing between its old view and E, so the maximum is still exact:
  Timeout(E), then the votes in VAT(E) and later.
- No header carries a TC.

With direct entry the walk's TCs do not exist. Only TC(E) exists, and it is in the journal as EntryTC,
which nothing in the export reads. The hand-off floor is derived from the committed QC's view, which
the commits after entry raise as usual.

## 7. Epoch boundaries (point 5)

On chain 94 an epoch is 200 views. The cutover entry crosses about 14 epochs.

- *Set at E.* On profile 1 the set is fixed (`EpochManager.SetFixedSet`, standard AM5). The set at E is
  the genesis set. `ExactValidatorSetForView(E)` returns it exactly (fixed membership is always exact).
- *Carried forward unchanged.* `advanceToView` loops `crossEpochBoundary` over every boundary in the
  gap. With nothing staged, `AdvanceEpoch` increments the epoch and keeps the set. Test:
  `TestFloorEntryEpochSets` (entry from 30 to 3008 on a fixed set: epoch = EpochForView(E), same set,
  exact).
- *Refused.* On a non-fixed set (not profile 1) the entry is refused (`ErrFloorEntryEpoch`, and the
  start fails; it never guesses) when:
  - a set change is staged (`HasStagedNext`), or
  - E lies in a later epoch than the current one. A set carried across a boundary on the assumption
    that nothing changed is not exact (aad18dceb: "exact sets come from activation and staged-record
    epochs only"). A change committed in blocks this member has not seen could apply there.

  Entry inside the current epoch with nothing staged is allowed. All four cases are in
  `TestFloorEntryEpochSets`, the refusal also through `Service.recoverState`. A staged record restored
  by `LoadStagedEpoch` / `RestoreStagedEpoch` counts as staged (on profile 1 the fixed set refuses it
  anyway).

rs cannot follow a far-ahead TC across epochs, so the target shape is gov5-only: floor entry in the 7
prep nodes; rs and n42-26 are rebuilt above F afterwards.

## 8. Measured in-process walk

Seven profile-1 members (tenure 8, rotate on, epochs of 200, fixed set), each behind its own Service
and store. They warm up to view 4 (three commits), then all restart with F = 1008.

| mode | start view | F = E | TCs to the first commit >= F | first commit view |
|---|---|---|---|---|
| off | 4 | 1008 | 132 | 1016 (= VAT(F)) |
| fixed-base | 4 | 1008 | 132 (same walk; only the timer differs) | 1016 |
| direct | 4 -> 1008 at start | 1008 | **1** (TC(1008)) | 1016 (= VAT(E)) |

Cutover numbers (VAT rule, computed): 14,741,721 -> 14,744,488 is 361 TCs with the switch off or
fixed-base, and 1 TC with direct. The first commit is at 14,744,496 in both.

**Fallback walk time.**

- The gov5 genesis for chain 94 has baseTimeoutMs 6000, maxTimeoutMs 30000, blockIntervalMs 8000.
- On the pin 3fc75ccb (AM45) the effective base is max(6000, ceil(3I/2)) = 12000 and the maximum is
  60000; that is the ~60 s per TC measured on N7.
- On this branch (main, AM46) `Profile1EffectiveTimeoutsMs` gives base_eff 6000 and max 30000.
- With fixed-base, each TC waits one base timer. The AM46a first arm is
  max(entry + T, anchor + m(0)) with m(0) = min(T, ceil(T*I/(2*base))) = 4 s and anchor <= entry + 8 s.
  So one TC takes 6-12 s on main, or 12 s at the pin's base.
- 361 TCs therefore take about **36-72 minutes** with fixed-base on the floor-entry build. With direct
  entry: one base timer (6-12 s) plus one round.

## 9. Paper (HotStuff-2, ePrint 2023/397)

Each point is checked against the code.

1. **Fig. 2, Pacemaker.**
   - "Set timers. Upon entering view v, where (v mod t+1) = 0, a party sets a view-k timer to expire at
     predetermined slots kτ, for k = 1 ... (t+1)." Inside an epoch of t+1 views a party moves on a local
     timer, with no certificate.
   - A TC is formed only at an "epoch-view": "send a timeout message ⟨wish, v+1⟩ ... forming a TC".
   - "(3) Advance. At any time, a party enters view v' where v' > v upon receiving a TC_v' ... or upon
     receiving C_{v'-1}(C_{v'-1}(B_k'))".

   Entering a view without a certificate is the paper's normal case: certificates serve
   synchronisation, not safety. Our pacemaker is stricter (a TC for every timed-out window). Floor entry
   is one certificate-less advance, followed by a TC that resynchronises, as at an epoch view.
2. **§4.2, Lemma 4.1** ("If a party directly commits block B_k in view v, then a certified block that
   ranks no lower than C_v(B_k) must equal or extend B_k").
   - The proof uses quorum intersection within view v (base case).
   - It uses the lock rule of the vote step: "Consider a proposal in view v'+1 ... this certificate must
     be ranked lower than C_v(B_k). Consequently, no honest party in set S will vote for it".
   - Nothing in it depends on how a party entered a view, and a party that skips views casts no vote in
     them.

   In the code: the entry keeps the lock and the vote record (AM48 5a watermarks) and votes nowhere
   below E. Every vote after it still passes `voteRefusedAfterTimeout` (floor, E7a) and the lock rule.
3. **Fig. 1, (1) Enter, without a double certificate.** "Otherwise, the party sends its locked
   certificate to the leader L_v ... the leader sets a timer P_pc + Δ, and then proceeds to the propose
   step", and (2) Propose: "B_k ... should extend the highest certified block". After floor entry this
   maps to:
   - time out at E; each Timeout carries the sender's HighQC (its lock);
   - TC(E) aggregates them, and its HighQC is the highest lock among 2f+1 members;
   - the leader of VAT(E) proposes extending it (section 5 (3)).
4. **Liveness (Theorem 4.3 proof).** "the pacemaker protocol [10, 19] ensures that parties enter a view
   within P_pc = 2Δ time of the view's leader". Here every member gets the same F in the same start
   and enters E at once, and TC(E) plays the role of the epoch view. That holds only if the members
   start together; the operator procedure must say so.

Conditions of this note (all four must hold):

- the same F on at least 2f+1 members (5 of 7), started together;
- nothing signed below F. This is enforced: the floor is raised to E and the node is never in a lower
  view. Tested in `TestFloorEntryFleetDirect`, which records every vote, CommitVote, Timeout, proposal
  and NewView;
- the first proposal is justified by TC(E). It is the only path: nobody can propose at E (floor), and
  VAT(E) is entered only on TC(E). Tested;
- F comes from the operator path only. Enforced and tested.

## 10. What is not covered

- The deterministic fleet tests are in-process. One test (`TestFloorEntryFleetServiceStartRealLibp2p`)
  starts seven members through `Service.Start` on real libp2p hosts with F = 1000 and checks they
  commit above F within 10 s; there is no flood or adverse-timing test.
- The rs and n42-26 ports are not changed; section 3.1 lists what they must accept if they ever run
  alongside floor-entered members.
- The switch is per node. Mixing `direct` with `off` members is covered only for the lower-floor case
  above.

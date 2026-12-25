# Floor entry: operator runbook section (DRAFT, 2026-12-18)

Status: draft. This goes with `vote-floor-entry.md`. The coordinator accepted floor entry for one use only:
cutover preparation. The launcher's prep verb does not exist yet; the coordinator writes it. Nothing
here changes any launcher.

## 1. Scope: cutover preparation only

`--consensus.floor-entry direct` is for one case: the cutover preparation fleet. All seven prep members
start together with the same operator floor F (`--consensus.vote-floor F`).

- Seven members is the procedure. Five (2f+1) is the minimum that still works. It is not a target.
- It is **never** used for an R5 rebuild, or for bringing one member back into a running fleet. In
  those cases the floor is about 20 views above the network, and the ordinary walk takes seconds. A
  single member that floor-enters gives up the Timeouts below F. A running fleet with one member down
  may need those Timeouts (mxb3 Q4).
- The default is `off`. `fixed-base` is the fallback that keeps the TC walk and only removes the timer
  back-off below the floor. It is not part of this procedure.
- The binary enforces the scope as well (design note 2.1, step 1). A `direct` start is refused, and the
  start fails, in these cases:
  - the datadir holds no consensus record, or only one marked as abstaining (genesis sync, a wiped or
    foreign datadir, a CP1 snapshot start, also after one start without a floor). Such a member signs
    nothing until it holds a commit above F, so it has to follow the others. Prep members never start that way: the launcher's `init` copies the source
    datadir's `chaindata/mdbx.dat`, and t-final-nowit carries the record (view 14,741,721, lock and
    committed QC 14,741,720; `nowit/hsinspect-nowit.txt`). A build with `--consensus.first-start-head` refuses
    every start of a validator on that record, with or without a floor: it shows no vote, Timeout or floor
    of the key (docs/REPLAY_V2_PROFILE1.md, "The replay's consensus record is not a vote journal");
  - E is less than 200 views (`FloorEntryMinGap`) above the member's view, or the member is already at
    or past E. A member rebuilt near the network (an R5 CP1 start at q + 1) is caught here. The gap is
    measured from the member's own view, so a member with an old record far behind the network is
    **not** caught by the binary: for it, the prep-verb-only rule (section 2) is the control;
  - the journal already holds a floor >= F (one-shot);
  - the engine has already handled anything.

## 2. Which verb passes the flag

- Only the launcher's **prep** verb passes `--consensus.floor-entry direct`. It passes it to all seven
  members, with the same `--consensus.vote-floor F`, in one start.
- The `start`, `restart`, `refloor` and rebuild verbs **never** pass it. They leave it at the default
  (`off`).
- A member that already entered E keeps its view and floor in its record. Restarting it without the
  flag does not lower either. Restarting it **with** the flag and the same F fails the start ("one-shot,
  the journal already holds a floor >= F"): drop the flag.
- **No journal-less restarts until TC(E).** Until TC(E) has formed and the first commit at VAT(E) is
  seen, every restart of a prep member keeps its vote store and chain data (no `--consensus.vote-store`
  change, no wiped datadir). A member restarted without its journal is refused with the flag, and
  without it starts floor-pending at its old view and abstains. It gets **no** floor from view reports
  before TC(E), with `--consensus.floor-from-reports` neither: every member at E withholds its reports until it holds TC(E). So it adds nothing to
  TC(E) and can turn a five-member start into a stall (section 4). Do not wait for the reports.

## 3. What to check at start

Each member logs exactly one WARN line when it enters the floor:

`hotstuff: floor entry: entered the operator vote floor without a certificate (cutover preparation only)`
`mode=direct F=<F> E=<E> fromView=<v> ...`

- All seven lines must show the same F and the same E. With F a multiple of 8, E = F.
- With the flag, every member either logs this line or **fails to start** with one ERROR line
  "hotstuff: floor entry refused: ..." (below). There is no silent no-op. A member that started with
  no line and no failure did not have the flag (or had no `--consensus.vote-floor`): it walks or waits
  as before.
- A start that fails with "floor entry refused: the validator set at the entry view is not known
  exactly" happens only on a chain without the fixed profile-1 set. Stop. Do not retry with a guess.
- "floor entry refused: not a cutover gap": E is less than 200 views above the member's view. Wrong F,
  or this is not a cutover. Stop and check F.
- "floor entry refused: the member is already at or past E, remove the flag": this member's view is at
  or above E already (it entered before, or F is below its view). Restart it without
  `--consensus.floor-entry` and **keep `--consensus.vote-floor F`**: a refused start does not write F
  to the record, and without the floor the member may vote at or below F.
- "floor entry refused: the member abstains until a commit above the operator floor": the datadir comes
  from a snapshot and has no record of the key. Restart it without `--consensus.floor-entry`.
- "floor entry refused: no consensus record and not a CP1 snapshot start": the datadir is not a copy
  of the source. Stop: it was not initialised by the launcher's `init`.
- "floor entry refused: one-shot": this member already holds F in its
  journal (it entered before, or started with F and the flag off). Restart it without
  `--consensus.floor-entry`; `--consensus.vote-floor F` may stay.

Expected next: after one base timeout (6-12 s), TC(E) forms, the leader of VAT(E) proposes, and the
first commit is at VAT(E) (E + 8 when E is a multiple of 8).

## 4. Stall: fewer than five members at F

**Symptom.** Members sit at E and keep re-sending Timeout(E). No TC(E) forms and no commit follows.

**Cause.** Fewer than five members entered E. For example, some started late, without the flag, or
with a lower F. Members at E never sign below E, so they cannot help the low members. The low members
cannot form TCs at their own views without them.

**Check.** Count the members whose WARN line shows the same F and E and that are not halted
(`hotstuff_safety_halted` = 0; a halted member logs the line and sends nothing). Members with a lower
floor or no line are the low members. A halted member is not restarted to repair the count: stop and
report.

## 5. Recovery

1. Restart the **low** members with the **same F** and the flag, through the prep verb. They enter E
   too. When five or more are at E, TC(E) forms and the fleet goes on. Those still below follow on TC(E).
   A low member that already started with the same F and the flag off is refused (one-shot). If that
   leaves fewer than five able to reach E, restart **all seven** through the prep verb with
   F' = F + 200 (a multiple of 8, `FloorEntryMinGap` above E): every journal floor is below F', so all
   enter E' = E + 200 together, form TC(E') and commit at VAT(E') (`TestFloorEntryFleetStallRecovery`:
   four members at E, three low with the same F and the flag off, then all seven with F + 200).
   This assumes 8 divides 200 (true on chain 94: tenure 8, epoch 200): the TC-enterable views then
   repeat every 200 views, so E' = E + 200 exactly and E' - E passes the 200-view gap. With another
   tenure or epoch length, recompute E' with `FloorEntryView`.
2. Never try to bring the members at E back down. Their view and floor are journalled and only rise.
3. If F was mistyped high on some members, refloor the others to that same higher F. The only cost is
   unused view numbers. Section 5 (2) of the design note explains why the gap is harmless.

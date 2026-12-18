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

## 2. Which verb passes the flag

- Only the launcher's **prep** verb passes `--consensus.floor-entry direct`. It passes it to all seven
  members, with the same `--consensus.vote-floor F`, in one start.
- The `start`, `restart`, `refloor` and rebuild verbs **never** pass it. They leave it at the default
  (`off`).
- A member that already entered E keeps its view and floor in its record. Restarting it without the
  flag does not lower either.

## 3. What to check at start

Each member logs exactly one WARN line when it enters the floor:

`hotstuff: floor entry: entered the operator vote floor without a certificate (cutover preparation only)`
`mode=direct F=<F> E=<E> fromView=<v> ...`

- All seven lines must show the same F and the same E. With F a multiple of 8, E = F.
- No line means no entry. Either the flag was missing, or the member was already at or above E. In both
  cases the member walks or waits as before.
- A start that fails with "floor entry refused: the validator set at the entry view is not known
  exactly" happens only on a chain without the fixed profile-1 set. Stop. Do not retry with a guess.

Expected next: after one base timeout (6-12 s), TC(E) forms, the leader of VAT(E) proposes, and the
first commit is at VAT(E) (E + 8 when E is a multiple of 8).

## 4. Stall: fewer than five members at F

**Symptom.** Members sit at E and keep re-sending Timeout(E). No TC(E) forms and no commit follows.

**Cause.** Fewer than five members entered E. For example, some started late, without the flag, or
with a lower F. Members at E never sign below E, so they cannot help the low members. The low members
cannot form TCs at their own views without them.

**Check.** Count the members whose WARN line shows the same F and E. Members with a lower floor or no
line are the low members.

## 5. Recovery

1. Restart the **low** members with the **same F** and the flag, through the prep verb. They enter E
   too. When five or more are at E, TC(E) forms and the fleet goes on. Those still below follow on TC(E).
2. Never try to bring the members at E back down. Their view and floor are journalled and only rise.
3. If F was mistyped high on some members, refloor the others to that same higher F. The only cost is
   unused view numbers. Section 5 (2) of the design note explains why the gap is harmless.

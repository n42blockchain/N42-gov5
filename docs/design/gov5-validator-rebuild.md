# Rebuilding a gov5 validator (design note, 2026-12-17, DRAFT for review)

Status: design only. Nothing here is in force. The procedure below needs the coordinator's approval and a
rehearsal before any operator uses it. The frozen launcher
(`manual-inputs-n7/gov5-n7-launcher.sh`, md5 89a035b3…7736) is not changed by this note.

## 1. Why this note

Rehearsal B (2026-12-17) rebuilt one validator under R5: rs rebuilt m3 from a snapshot with floor network
max + 20. It voted at the floor + 1 and the fleet committed at that view. The gov5 launcher has no
equivalent. It can make a key-less follower from a bundle (`follower-init`, `follower-start`), and it can
start validators from a copy of the cutover source (`init`, `start`, `restart`, `refloor`). It has no
verb that rebuilds one validator while the network runs. Until a reviewed procedure exists, a gov5
member whose state is lost or doubtful stays down (R1), and the fleet runs without it.

## 2. Rules that bind any rebuild

- **R1:** a validator's consensus state (consensus record in chaindata, vote journal, separate vote store)
  is never restored from a copy. A rebuild starts from an empty datadir. Its chain state comes from a
  bundle that is verified against the genesis validator set. Its consensus state starts empty, and the
  operator vote floor carries safety.
- **R5:**
  - Stop the old instance first, by real pid, and verify it is gone by number (amendment B, 2026-12-17).
  - Floor = the highest view seen on the network at that moment + 20, and also above the key's own
    highest signed view.
  - Before the network passes the floor, a commit above the reading must appear in the member's log.
  - Rebuild one member at a time.
- **R4:** the init must reproduce the export's live key count (accounts, slots, accounts + slots).
- **R6/R7:** the CPU set is 64-98,100-127, and the record shows `Cpus_allowed_list` of the real pid.
  Loopback/allowlist per the version in use.
- **R5 p2p addendum:** with the connection allowlist, keep the p2p identity (`network-keys`) across the
  rebuild, or update every member's list first.
- **One key, one process:** the key is used in place, never copied, and only after the old process is gone.

## 3. Proposed procedure (one member, index i, on a running network)

1. **Decide.**
   - The coordinator names the member and gives a GO for its key, as for any n7 key use.
   - The other members are healthy, judged by head height (amendment E). At least a quorum must stay up
     without member i.
2. **Stop and record.**
   - Stop member i by its real pid and check the pid is gone by number. Then check the ports are closed.
   - Read the key's highest signed view: `OUT=<file> IDX=i maxviews` (journal + logs; a FAIL is reported,
     never retried blindly).
   - Seal the old datadir: the key file is removed and SEALED is written. The datadir stays as evidence.
   - Copy its `network-keys` aside, path only, mode 600. It is the p2p identity, not a validator key.
3. **Bundle.**
   - **Preferred:** `init-snapshot --from-peers`. It fetches the bundle from running members and verifies
     each piece: the QC against the genesis set, the header chain, header(P+1).Root against the rebuilt
     QMDB forest, and the JSONL against live leaves.
   - **Alternative:** a G4-style export from a running gov5 member. The launcher's `export` reads node0
     only, so this would need a parameter in a new launcher version.
   - R9 applies to the export (at most 3 tries, rmdir of an empty bundle dir).
4. **Init.**
   - Run `init-snapshot` into a new, empty datadir (`$ROOT/node<i>-rb<n>`). Never reuse the old one.
   - Record from the init line: head P, post-state root, accounts, slots, live leaves, anchor QC view.
   - Check the R4 numbers against the bundle.
   - Restore `network-keys` from step 2, then place the BLS key in place from KEYS/KEYDIR with the existing
     one-key-one-process checks.
   - The import writes the committed-head marker at P (`internal/snapshotjoin/import.go`).
5. **Floor.**
   - Read the network's highest view from two running members (gov5 log `"view":` maximum, or the peers'
     status), then compute F = max(network max + 20, key's maxviews value + 1).
   - The launcher's floor gate also requires F > MAX_SIGNED_VIEW of KEY-VIEWS.md. In live operation that
     holds automatically, because the network is far above it.
   - Tell the coordinator the reading, F and its two inputs before the start.
6. **Start.**
   - Start the validator with `--consensus.vote-floor F`, the same flags as `start_validator`, under taskset.
   - Write FLOOR_SET, record the pid and its `Cpus_allowed_list`, and check
     `operator vote floor ... effectiveFloor F` in the log.
   - With the main build (39e133ea or later), the start logs the verified restart C or its absence, and the
     first durable marker write.
7. **Confirm (R5).**
   - Watch the member's log for `received Decide, committing block` (or `hotstuff: block committed`) with a
     view above the step-5 reading. It must appear before the network view passes F.
   - If none appears and the chain only timed out, stop the member (pid gone by number) and refloor higher
     (step 5 again, the old floor + 20 at least).
   - When it has voted at a view > F and the fleet committed it, report the first vote, first commit vote
     and first fleet commit views to the coordinator. Only then may another member be rebuilt.
8. **Close.**
   - Record the new datadir path, its FLOOR_SET and the bundle sha256 list.
   - The sealed old datadir is deleted only under the owner's confirmation with literal paths.

## 4. What is missing today (work items, each needs approval)

1. **Launcher:** a `rebuild` verb in a NEW launcher version. The frozen file is never edited. The verb
   does steps 2-6 with the same gates as `start`:
   - pid gone by number before maxviews and seal;
   - an empty target datadir;
   - the R4 check;
   - F > max(network reading + 20, maxviews + 1, MAX_SIGNED_VIEW);
   - one key, one process.

   It writes a FLOOR_SET line and a record file. Step 7 stays an operator step: no code enforces it today.
2. **Export source:** `export` should take the node index (today it is node0 only). Otherwise
   `--from-peers` becomes the only bundle path, and it is not yet rehearsed with gov5 as the receiver of a
   validator rebuild.
3. **Network max view reading:** a small read-only helper that prints the highest view in two members'
   logs, with time stamps, so the R5 reading is reproducible and goes into the record.
4. **Coded commit check (R5's open main item):** the vote rule "every vote extends the committed head"
   would turn step 7 from an operator check into a refusal. It is in the committed-head rule work
   (`docs/design/committed-head-vote-rule.md`) and is not assumed here.

## 5. Rehearsal plan

Once items 1 and 3 are approved and built, run the rehearsal on a stopped-fleet copy only. The rehB fleet
at view 14,744,480 qualifies if the owner keeps it; it needs no walk. The run:

- rebuild gov5 m1 while m0, m2-m6 run;
- one refloor case (start with a floor the network passes before any commit is seen: the operator must
  stop and refloor);
- one refused case (F ≤ maxviews + 1 must be refused).

Pass: the rebuilt member votes above F, the fleet commits it, there is no timeout beyond the R5 wait, the
key max for the member is above F, and KEY-VIEWS.md is updated at the stop.

## 6. Open questions for the coordinator

- Is `init-snapshot --from-peers` acceptable as the primary bundle path for a validator rebuild? It is a
  network fetch verified against the genesis set. Or must it be a gov5 export?
- Should the rebuilt datadir keep the member's old p2p identity always, or only when the allowlist is on?
- Who reads the network max view for R5 when the rebuilt member is gov5's: gov5 from its own other member,
  or the coordinator from all clients?

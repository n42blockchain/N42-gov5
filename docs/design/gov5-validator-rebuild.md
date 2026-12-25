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
   - **Preferred:** `init-snapshot --from-peers`. It fetches the bundle from running nodes that
     serve their state (`--sync.serve-state`, which a validator refuses, so not the members) and verifies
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
     `operator vote floor ... effectiveFloor F` in the log. A later build logs `operator vote floor: this
     member signs nothing until it holds a commit above it` with `operatorFloor F` instead: the member then
     signs its first message only after it has that commit with its block, and step 7 comes after it.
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

## 7. Coordinator rulings on section 6 (2026-12-17)

These rulings supersede the corresponding text above.

1. **Bundle path.**
   - The primary path is a bundle exported from a RUNNING member by its operator (G4 export, R9), as rs and
     26 did in rehearsal B. Its origin is recorded, and it needs no network trust at rebuild time.
   - `init-snapshot --from-peers` is secondary. It is allowed only once a test of its own shows that it
     applies the same checks (anchor commit QC verified against the genesis set, every block hash-linked to
     the anchor) and that it fetches from listed members only. The procedure names it only after that test.
   - So the missing item that matters most is **export from any node index**: section 4 item 2 comes first.
2. **p2p identity.** Keep the old p2p identity ALWAYS. Every other member's static-peer list and allowlist
   names it, and a rebuilt member that changes identity cannot be told from an outsider (rs reused m3's node
   key). The consensus key and the identity key both stay. Only the datadir is new. The old datadir is kept
   aside until the rebuild is confirmed.
3. **R5 network-max reading for a gov5 member.**
   - Take the highest of readings from at least two running members of at least two clients, so not only
     gov5's own view, at the moment the old process is verified gone.
   - Record the reader and the two values.
   - F = max(that + 20, sealed maxviews + 1).
   - A read-only helper is fine as a tool, but the rule is the two-client reading.

The rehearsal on rehB waits for the owner's answer on keeping it.

## 8. Export from any node index (design half-page, 2026-12-17)

What the export takes, from `internal/snapshotjoin/export.go` and `cmd/n42-reth-state-dump`:

- **P (pivot):** the source node's own QMDB applied head (`rawdb.ReadQMDBApplied`), read in one read
  transaction together with its block, the chain config and the state. P is a property of what that node has
  executed. It is not tied to being leader or to index 0.
- **Q = P+1:** the export waits up to `--anchor-wait` (default 2 m) for header(P+1) to be stored and for a
  commit QC of P+1, so the bundle's post-state root (header(P+1).Root, k = 1) is certified. When only a QC of
  a later block is stored (for example, P+1 was committed through it after a view timeout), the export fails; export again,
  the pivot is then the new applied head. `--bundle-format 1 --allow-later-anchor` accepts the later QC, which
  n42-26 does not adopt. Export tools built before 2026-12-22 accept it silently: check that `anchor_block_number` is
  `pivot_number` + 1 in `bundle.json`.
- **Format:** `n42-cp1-bundle/2`, or `/1` with `--bundle-format 1`. For `/2` the export also waits until this
  node has executed P+1, writes `next-block.rlp` and `codes.bin` always, and names the state root after P+1.
- **Anchor:** that commit QC (rehearsal B: QC view 14,743,522 on block 14,741,731).
  - A validator stores the commit QCs of blocks it committed, from its own Commit/Decide.
  - A follower stores them from Decide (`received Decide, committing block`).
  - So any node that commits blocks, at any index, validator or follower, produces the same three items. Two
    nodes exporting at the same moment may pick different P, both valid.
- **A follower source** must hold that commit QC verified: the QC it stored from Decide must have passed its
  own verification against the validator set. Otherwise the export waits or fails; it never writes an
  unverified anchor.
- **The importer** (`init-snapshot`) verifies the anchor against the genesis validator set and the header chain
  and recomputes the root. **Its checks are unchanged whatever the source** (validator, follower, any index).
- Coordinator ruling 2026-12-17: this design is accepted (P = the source's own applied head, Q = P+1,
  anchor = the commit QC reaching Q; EXPORT_IDX in a new launcher version, default 0; R9 unchanged).

Launcher change, in a NEW launcher version (the frozen one is untouched):

- `export` takes `EXPORT_IDX=<i|follower>` (default 0, so today's call keeps its meaning) and reads
  `$ROOT/node<i>/chaindata` or `$ROOT/follower/chaindata`.
- It refuses unless that node is RUNNING (the anchor needs a live commit), and it refuses `SEALED` nodes.
- The bundle directory becomes `$ROOT/bundle-<i>-<date>`, so two exports never share a path.
- The record (`export.out`, `bundle.sha256`) names the source index, its pid and its head at the time.

Choice of source for a rebuild:

- Never the member being rebuilt.
- Prefer a member of the same operator that is committing normally (head height current, amendment E).
- A gov5 follower is as good as a validator, because it holds no key, and it is the safest source.

**R9 race unchanged:** "does not extend pivot" means the source committed past P on another lineage while the
export read P (the exporter reads more than one snapshot). The rule stays: at most 3 tries, rmdir an empty
bundle dir. The exporter fix (one read snapshot for the whole export) is a separate main item, already queued;
with it, R9 goes away for every index alike.

Test before the procedure names it: export from node 1 and from the follower of a running fleet, import each
with `init-snapshot` into an empty datadir, and compare P/Q/anchor and the post-state root with an export from
node 0 taken at the same P (or check that both roots equal header(P+1).Root for their own P).

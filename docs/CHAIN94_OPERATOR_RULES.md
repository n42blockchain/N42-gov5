# Chain 94 operator rules (gov5 nodes)

Standing rules for operating gov5 validator and follower nodes on chain 94.
They supplement the N7 cutover runbook
(`/data/n42-build/release-chain94/OPERATORS_CHAIN94_N7_CUTOVER.md`).
Each rule names its source and date.

## R1. Never restore a validator's consensus state from a copy (2026-12-13, perf coordinator ruling, all three clients)

A validator's consensus state is never restored from a backup, snapshot or
copy, whole or in part. That state is:

- the consensus record in the datadir (chaindata);
- the independent vote store (`hotstuff-votes`), when one is used;
- the vote journal.

If a validator's state is lost or doubtful, the validator stays down. It is
rebuilt by sync from a peer, with a vote floor set by the operator rule
already in force (`--consensus.vote-floor`). The floor is never lowered.

Why: the HotStuff-2 vote rule (`IsSafeToVote`,
`internal/consensus/hotstuff/round_state.go`) compares only the justify
QC's view with the locked QC's view. At restart the persisted lock is
installed as stored. Nothing checks it against the vote journal, and the
record has no checksum. Suppose a partial restore replaces the lock with an
older valid QC while the vote journal stays intact. The restarted validator
then accepts a proposal justified between the old lock and the true one. A
Byzantine leader can use that to commit a block that conflicts with an
already committed one. Normal operation cannot lower the lock:
`mergeQCMonotonic` keeps the higher view. A start-time guard is going to
main. Owner decision (2026-12-13): no re-pin for this gap. Pin 3fc75ccb
stays, and this rule carries the cutover.

Separate vote store: on the pin it is enabled only with
`N42_SEPARATE_VOTE_DB=1` (`internal/node/node.go`, `ConfigureVoteStore`).
Without it the consensus record lives in chaindata only, so there is a
single copy and no merge from a second copy.

## R2. A leader whose proposals are rejected right after a restart (2026-12-13)

A gov5 leader whose proposals are rejected right after a restart recovers
at the next commit by another leader. Do not restart it again and do not
lower a floor.

Why: at restart the node installs its persisted committed QC without
verifying it, and as leader it embeds that QC in its own proposals. If the
stored copy is damaged, peers reject those proposals. The next commit by
another leader replaces it. This is a liveness gap only; a fix is planned on main.

## R3. Start the launcher from a clean shell (2026-12-13, perf coordinator)

The frozen gov5 launcher does not clear the environment: it has no `env -i`
and no exports. Node processes inherit the operator's shell, and the node
reads many `N42_*` switches from it. For example, `N42_SEPARATE_VOTE_DB`
decides whether a second consensus-record copy exists, and others change
execution, storage or consensus behaviour.

Before starting the launcher, check that this prints nothing:

    env | grep '^N42_'

If it prints anything, unset those variables or open a new login shell. Do
not edit the launcher; it stays frozen. The names the pin's `n42` binary can
read are listed in `docs/CHAIN94_PIN_N42_ENV.txt`. That list is generated
from the pin sources and is a superset.

With a clean shell, m0/m1 keep the consensus record in chaindata only, as a
single copy. That is the mode R1 assumes.

## R4. Every member's init must reproduce the export's live key count (2026-12-14, perf coordinator)

At the cutover the operator records two numbers from the export's `bundle.json`: `qmdb_live_leaves`
(account leaves plus storage-slot leaves in the state tree at the pivot) and `accounts`. Every
n42-rs and n42-26 member's init reports how many accounts and storage slots it imported. Before any
member starts, each member's accounts + slots must equal `qmdb_live_leaves`. On a mismatch, stop the
cutover: start no member.

Why: an account leaf with nonce 0, balance 0 and no code is a live key in the gov5 tree. An init that
skips it, or a client that reads it as absent, would reach a different state root on the first block
that touches it. The current pin's data holds none: 0 of 6,733,137 accounts at height 14,700,568,
and rs's row count at the N7 bundle equals its live key count. This rule makes the check part of
every cutover instead of a one-off.


Amendment (2026-12-14, outside review of the gate): checking the sum alone can hide a missing row. For
example, n42-rs counts a zero-value slot row in the dump as a slot although it is no leaf. So each n42-rs
and n42-26 member's init must report, each separately:
- accounts == the export's `accounts`;
- slots == the export's `storage_slots`;
- accounts + slots == `qmdb_live_leaves`.
n42-rs's and n42-26's numbers must also equal each other. Any mismatch stops the cutover. At the N7 cell all
of these held: 6,755,988 accounts, 24,587 slots, 6,780,575 live leaves, on both n42-rs and n42-26.
gov5's export never writes a zero-value slot row. The plain writer deletes a zero slot
(`PlainStateWriter.WriteAccountStorage`), and the export authenticates every slot row against a live QMDB
leaf (`VerifyExportValue` in `internal/snapshotjoin/jsonl.go`), which a zero slot does not have.
## R5. Starting a rebuilt validator (2026-12-14, perf coordinator ruling, all three clients)

A rebuilt validator is started only after its old instance is stopped. Its vote floor is the highest
view seen on the network at that moment plus 20, never the old instance's last signed view.

Before the network view passes the floor, the operator confirms in the member's log a commit at a view
above that reading:
- gov5: `hotstuff: block committed` with `view=V` (any member), or `received Decide, committing block`
  with `view=V` (a follower);
- n42-rs and n42-26: their Decide lines.

If no such commit appears (the chain only timed out), stop the member and restart it with a higher floor.
Rebuild one member at a time. Start the next only after the previous one has voted again.

Why: a rebuilt member has lost its lock. Until a commit raises it, one of its votes could back a block
that conflicts with one it had commit-voted. While below the floor, gov5 still processes Decide and
PrepareQC and raises its lock (pin 3fc75ccb: `timeout.go:747`, `:794-795`; `proposal.go:863-865`). The
raised lock is on disk before its first vote (`engine.go:418`). Nothing in the code enforces the commit
check, so it is an operator step. The coded rule ("every vote must extend the committed head") is a main
item; a design note comes first.

Relation to R2: a rebuilt member can be leader above its floor before it has seen a commit. Its proposals
are then rejected because its lock is low. That costs liveness only, and R2's remedy applies: wait for
the next commit by another leader. Do not restart it and do not lower its floor.

Addendum, p2p identity (DRAFT, for the version that carries the connection allowlist, phase 1 of the
gossip-flood fix, branch `feat/p1-allowlist-min`): the p2p identity key is part of what a rebuild keeps or
re-registers. The other members list each validator by its peer id (`--consensus.member-peers`); a rebuilt
validator with a new key is refused by all of them and reaches nobody. Keep the key file (the default key
path under `--p2p.static-id`, or the `--p2p.priv-key` file) across the rebuild, or record the new peer id
(the start line `p2p: this validator's peer id`) and update every other member's list before the start.
gov5 refuses to start a Profile-1 validator with a non-empty list unless the identity is fixed
(`--p2p.static-id` or `--p2p.priv-key`).

## R6. CPU affinity of every member (2026-12-15, perf coordinator ruling, all three clients)

Every n7 member process runs with a CPU affinity that excludes CPUs 99 and 227. Those two CPUs are one
physical core with a history of wrong vector results and process crashes. This is an operator procedure only:
the frozen launcher is not edited and the pin does not change.

Core set: PLAN-N7 §5 gives the members (gov5 m0, m1 and the follower included) CPUs `64-98,100-127`, and
tools `32-63`. Where no set is assigned, use `0-98,100-226,228-255`.

gov5 wraps every launcher call that starts a process (start, restart, follower-start); the children inherit
the affinity:

    taskset -c 64-98,100-127 gov5-n7-launcher.sh <command> ...

After the start and before the cutover go, record the affinity of every member pid:

    for p in <member pids>; do echo "$p $(grep Cpus_allowed_list /proc/$p/status)"; done

Use the real node pid, not the setsid wrapper. A member whose list contains 99 or 227 is stopped and
restarted correctly under the restart rules in force: the old instance is stopped first, and the
consensus state is left untouched.

At the N7 cell, no affinity record exists for the gov5 members: the frozen launcher sets none, and the gov5
notes record no wrapper.

## R7. Consensus ports reachable only from the other members (2026-12-16, perf coordinator ruling, all three clients, in force now)

The consensus ports of every n7 member accept connections only from the other members' addresses, enforced
outside the node (loopback or a private interface, or a host firewall allowlist). The operator records the
listening addresses and the allowlist of each member before the go. No member's consensus port is reachable
from the public network until pre-queue sender checks are in the running version.

Reason: with the n7 genesis carrying no peer-id bindings, a member accepts consensus messages from any
connected peer. On n42-26's pin one peer filled the inbound queue with future proposals in about 1 s and
displaced an honest message. gov5 gossip is likewise enqueued before signature and validator checks, and
the pin has no per-peer limiter (docs/OPEN_ISSUES.md, "Inbound queues drop ...").

Pre-go check for the version that carries the connection allowlist (DRAFT, phase 1 of the gossip-flood
fix, RULING-flood-phase1-connection-allowlist-2026-12-16; branch `feat/p1-allowlist-min`):

- [ ] **Lists recorded and non-empty on every member.** For each member, `--consensus.member-peers` (the
      other members' peer ids, preferably as `<validator index>=<peer id>`) and `--p2p.allow-peers` (that
      operator's own relays and followers) are recorded before the go, and neither the member's start
      line nor its log shows `runs WITHOUT a connection allowlist`. A member with an empty list starts
      without the allowlist and logs that ERROR line every minute. From the version that checks consensus
      messages before the engine on, it does not start at all; `--consensus.no-member-list` allows it for
      test networks and is never used on chain 94.
- [ ] **Every member is also a `--p2p.peer`.** With the allowlist on, discovery is off and a node dials
      only its `--p2p.peer` static peers; `--consensus.member-peers` gives identities, never addresses (a
      multiaddr in an entry is read for its peer id only). Each member's `--p2p.peer` names every other
      member's address, and its start log has neither `consensus members with no dial address` nor
      `connection allowlist on but no members listed`.
- [ ] Every member's log is free of `configured consensus member not connected` and of
      `consensus member list names fewer peers` once all members are up.

Known behaviours of that version (not faults):

- **Member disconnect rule.** A member sending on the Rotor direct stream (`/hotstuff_direct`) above its
  budget (`--consensus.peer-rate` 1024 msg/s, `--consensus.peer-burst` 4096) is refused the excess; if it
  keeps offering about 4096 msg/s or more (refusals at least 3x the rate, under 250 ms apart) for 10 s,
  it is disconnected, never denied: the static-peer watch redials it, and its gossip is lost until then.
  No honest catch-up or view change reaches that rate.
- **A listed relay is not a member.** A peer on `--p2p.allow-peers` (a relay, a follower) that floods the
  direct stream for 1 s is disconnected and denied for `--consensus.nonmember-deny` (default 2 min); it
  reconnects after that.
- **False messages cost the peer that delivers them.** From the version that checks consensus messages before
  the engine on, a peer whose false messages use up its share of checking time waits; when 128 of its
  messages wait, new ones are refused and the log has `ALARM hotstuff: a configured peer sends more false
  consensus messages than this node can check`, at most once a minute. Copies of the same messages from other
  members still count, so the view goes on. Report the line and the peer; do not remove the peer from a list.
- **Engine WARN lines are rate-limited on every chain.** Each engine refusal WARN text is logged at most once
  per 10 s, and `timeout received` once per sender per second. Do not time events from these lines.
- R7 stays in force until every validator runs this version and its lists are recorded. Opening any
  consensus port to the public network needs a separate ruling after that.

## R8. A member whose execution head is stuck (2026-12-16, perf coordinator ruling, gov5)

A member whose execution head is stuck while the network commits: stop it (the real node pid, not a wrapper),
restart it on the same datadir from a shell with no `N42_*` variables, under R6's affinity. Check that it
reaches the network head and votes in views above its journal's last view. A restarted leader that is refused
waits for the next commit (existing rule). If the restart does not recover it: rebuild by sync under R5.

Basis: Profile 1 liveness tests on the pin 3fc75ccb and on main (docs/OPEN_ISSUES.md, "Inbound queues drop
..."): body withheld 20 s, restart from behind, restarted leader refused; plus the real restarts of the n7
joint rehearsals for the sealed-header path, the header vote gate and the Profile 1 view timer.

## R9. The G4 export fails with "does not extend pivot" (2026-12-16, perf coordinator ruling, gov5)

If the export prints `canonical block N does not extend pivot N-1`: nothing was published. Check that
`<ROOT>/bundle` is empty and remove it with `rmdir` (never `rm -r`; if `rmdir` refuses, stop and report).
Wait for the next commit, run the export again. At most 3 tries; a third failure stops the cutover step and
is reported. Never use a bundle from a run whose output printed that error. Record P, Q and the anchor view
of the bundle that is used.

Basis: the exporter reads the pivot (the QMDB applied head) and the canonical chain in different read
transactions while node0 runs; on a live gov5 follower (cell 4391, 1 block/s) one export failed this way and
the retry passed. Seen once in 47 live exports (0/20 with the pin tool, 0/20 with the main tool, 4 s apart), shortly
after the node had started: let node0 commit a few blocks before exporting. Same code on the pin 3fc75ccb (internal/snapshotjoin/anchor.go:286). Fail-closed: the tool
stages under `<ROOT>/bundle/.stage-*` and removes the stage on error (pin export.go:60, :72), so the bundle
directory is left empty; the frozen launcher creates it before running the tool (gov5-n7-launcher.sh:203)
and refuses an existing one (:202), hence the `rmdir`. Fix (one read snapshot) is queued for main, not the pin.

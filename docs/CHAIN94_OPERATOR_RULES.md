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

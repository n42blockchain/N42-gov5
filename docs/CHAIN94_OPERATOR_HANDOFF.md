# Chain 94 operator handoff: 47dfc73a to the new pin

Audience: the operator moving chain 94 (Profile 1, HotStuff, 4 validators and
one follower) from the old binary 47dfc73a to the new pin.

- Pin: `a60ab6faa705378c15dd0a9fdf68ed19748df546` (short a60ab6fa)
- Binary sha256: `1e443da4a53efc3344beff1cb84179ac6dbc8022eea8f7fdedabe240491d7b5b`
  (the rehearsal binary, go1.26.8 linux/amd64). Rehearsal on chain 4352 in
  progress; final confirmation after mxup step 2.

Verified against a60ab6fa. The log, event and fusion branches
(fix/getlogs-deferred-bloom, fix/event-send-nonblocking, fix/logs-followups,
fix/replay-writes-log-index, fix/fusion-hash-guard) are all ancestors of the
pin, so everything below is on it. "source" notes are file:line at a60ab6fa.

## 1. Build

```
git checkout a60ab6fa
GOTOOLCHAIN=local CGO_ENABLED=1 go build -p 8 -tags nosqlite,noboltdb -o n42 ./cmd/n42
sha256sum n42        # 1e443da4...491d7b5b (full value above)
```

Operators should run the identical binary: copy the rehearsal binary and check
its sha256 against the value above, rather than rebuild. A rebuild is not
guaranteed byte-identical (source: /data/blockchain/gov5-work/p1mixed/PIN-gov5-a60ab6fa.md).

- Build tags `nosqlite,noboltdb` are the project default (Makefile:37-39 builds
  with `-tags $(BUILD_TAGS)`); CGO is required for MDBX and libsecp256k1.
  go.mod:3 pins `go 1.26.8`, so `GOTOOLCHAIN=local` needs a local Go that old.
- The Makefile adds `-trimpath -buildvcs=false` and git ldflags. A plain
  `go build` as above will NOT be byte-identical to a `make n42` binary. Build
  the way the rehearsal built it, then compare the sha256; if it differs, use
  the copied binary.
- **Never start an older binary on a datadir the new one wrote.** The new
  binary writes keys and markers the old one does not know (section 3), and a
  Profile-1 datadir is not safe to roll back by binary swap. Keep a copy of
  each datadir from before the first new-binary start if you need a way back.
  Such copies go back only for all members together, from copies of one full
  stop, with a floor, on the developers' word; never for one member alone
  (section 5, step 4).

## 2. Start commands

The new pin needs no flag change from 47dfc73a. No flag is added that a
validator or follower must pass; `--rpc.maxfilters` (section 3) is optional.
The timer change (section 3) has no flag.

Real chain-94 commands, quoted from
/data/n42-build/release-chain94/OPERATORS_CHAIN94_CUTOVER.md (lines 226-245;
the same flag set is built in /data/blockchain/gov5-work/p1mixed/mxcp1L/mxl.sh:48-58):

```
# validator
n42 --chain private --profile n42 --data.dir <validator datadir> \
  --p2p.no-discovery --p2p.local-ip <ip> --p2p.host-ip <ip> \
  --p2p.tcp-port <tcp> --p2p.udp-port <udp> --p2p.min-sync-peers 0 \
  --http --http.addr 127.0.0.1 --http.port <rpc> --http.api eth,web3,net,txpool \
  --engine.miner --engine.etherbase <validator address> \
  --p2p.peer <rs1> --p2p.peer <rs2> --p2p.peer <validator 3> --p2p.peer <follower>
# follower (no key): same, without --engine.miner/--engine.etherbase, plus
#   --ws --ws.addr 127.0.0.1 --ws.port <ws>
```

- Profile-1 datadirs run only from their stored config: `--chain private`
  (source: internal/node/node.go:306).
- From the version that checks consensus messages before the engine on, a
  validator also needs `--consensus.member-peers` (the other members' peer ids)
  and `--p2p.allow-peers` (its own followers and relays); it does not start
  without the first. See docs/CHAIN94_OPERATOR_RULES.md, R7.
- While members are upgraded to that version, one at a time, the P2P ports stay
  closed to everybody but the members, and each member keeps at least two other
  members connected as direct peers.
- `--consensus.vote-floor`: cmd/n42/cmd.go:150. Only for a start that has to
  supply a floor (section 5).
- A brand-new profile-1 chain does not start by itself. Its validators have no
  vote record, so they abstain, and an abstaining validator sends no view
  report. Start every validator once with `--consensus.vote-floor 0`, which
  says that its key never signed anything on this genesis, not even a Timeout.
  **Remove the flag after the first start.** Never give 0 to a key that may
  have signed: after a full wipe of the datadir nothing can detect the mistake.
- Floor 0 is for keys that signed nothing on this genesis. If more than f members
  of a chain that has run have no usable record, whether lost or refused or
  because they abstain, stop and ask the developers. No floor alone brings them
  back: each waits for a commit above its floor, and too few are left to make
  one. The chain starts again in one of two ways only, on the written word of the
  chain's owner, and never on the old genesis with empty datadirs, whatever the
  floor:
  - The state is kept. All members get new datadirs, copies of one replay output
    with the same head (number and hash), and start with the same
    `--consensus.vote-floor F`, above every view that any of the keys may have
    signed (section 5, "A floor for a lost record"), and with `--consensus.first-start-head` (docs/REPLAY_V2_PROFILE1.md). The
    head of the output must not be below the highest block that any old datadir
    shows as committed. If the output ends lower, stop and ask.
  - The state may be given up, as on a test chain: a new genesis with another
    genesis hash, and new datadirs.

  Keep the old datadirs and their records as they are, and never start them again.
- Some members may also begin anew with `--consensus.first-start-head` beside others that go on in their
  old datadirs. P is the head that the flag names. C is the highest block that any old datadir shows as
  committed or has a commit certificate for. Show and write down all of this before the first start:
  1. The old datadir of every key was read, those of the members that go on too. C is P or stands on P.
     Each member that goes on holds C and its certificate, with its lock at C or above. If a datadir
     shows a first-round certificate above C, a member that goes on holds it too. If one datadir cannot be read, or
     one of these does not hold: do not give the flag, stop and ask.
  2. The members that go on use their own latest datadir, never a copy. All of them are up, and all of
     them stay up until the phase ends.
  3. The flag goes to so few members that no quorum can form without every member that goes on. With seven
     members of which 0 and 1 go on, that is three members at most. All other members stay off.
  4. The old datadir of each member that begins anew is never started again, and its process is gone.
     All that begin anew get the same F, above every view that any key may have signed.
  5. The chain's owner has named P, C, F and the members in writing.

  The phase ends with the first commit above F that all running members hold. From then on nobody gets
  the flag. The other members start after it, with F alone. If a member that goes on is lost before the
  end, or one that began anew loses its datadir, stop all members and ask.

  A key gets the flag once, in whatever datadir: once it has signed after such a start, its next new
  datadir starts with a floor alone. The datadir must be the output of a replay; one made by
  `n42 init-snapshot` is refused.
- With one vote store, a Timeout in view 1 leaves no other trace in the
  datadir, so floor 0 is given once, at the first start, and then removed. For
  the stronger guarantee on a new chain, set `N42_SEPARATE_VOTE_DB=1` from the
  first start: then the record has two copies.
- Without a vote record, a floor is refused when it is not above the highest
  view of the stored blocks. That view is only the least that is known. The
  floor must be above every view the key may have signed: section 5, "A floor for
  a lost record". A follower that becomes a validator gives a floor above its
  head.
- A lost record beside a stored block whose header names a far view H: a floor up
  to H is refused, and one above H is taken but waits until the chain passes H.
  The way out is a new datadir without that block, synced or made from an export,
  with a floor by the same section. The old datadir is kept and never started
  again. Ask the coordinator before, and show in writing that no other process or
  copy uses the key, how the floor was worked out, and that no member holds a
  certificate of view H-1 or above.
- A chain with one validator has nobody else to make the commit that a lost
  record waits for. Such a start is refused; the chain begins anew with another
  genesis.
- A validator with a floor sends no view report until it holds a certificate
  that enters its floor or a later view. A validator that lost its record
  gets no floor from view reports either: it signs nothing until its operator
  gives one, and says so at intervals ("this member has no vote floor"). Only a
  start with `--consensus.floor-from-reports`, for test networks, takes a floor
  from the reports of 2f+1 others. Nothing stores that flag. After a restart a
  floor collected before is only the least value of the next one.
- A member that waits above the view of an own message, and lost a message
  unchecked since, gets no floor from its operator in that data directory. The log
  says "this member needs a new data directory". Its floor there has to be above
  that view too (`ownMessageView` in the log line).
- A stalled chain alone does not silence its validators: each holds the
  certificate by which it entered the stalled view.
- A running validator signs nothing at all while
  - it abstains: its record is lost, or it waits for a commit above the view of
    an own message that is not in its record;
  - it is halted, whatever the kind of halt, also after a restart with the halt
    file;
  - its own execution refused a committed block and has not taken it since, or
    it refused a block and cannot tell yet whether that is a committed one;
  - it has stopped signing: a restore check failed, or the end of a wait reached
    only one of its two stores;
  - its record cannot be written: each signature waits for that write.

  A block whose build began before that may still be sealed; it does not leave the
  node.

  It gives no votes and no proposals, but may send Timeouts, while its view is not
  above its floor, or while the last commit has no place on its chain. It answers
  no view report request while the certificates it holds do not lead above
  everything it has signed or above its floor, as after a restart in a view that
  it signed in.
- The file `<datadir>/hotstuff-safety-halt` means that the member is halted. It
  neither votes nor produces while the file is there, also after a restart. The
  file names the kind of halt, or each of them if there are more:
  - COMMITS ON TWO CHAINS: the member found verified commits on two different
    chains. Its evidence is in the consensus database too: without the file the
    next start halts again. The member stays halted; keep the directory and the
    evidence file as they are and wait for the owner's written word.
  - SECOND SIGNER: for the second time a message with this member's signature was
    not in its record. The other process or the copied directory has to be found
    and stopped first. After the halt the member does not sign at once; it waits
    for a new commit above every view heard.
  - OWN DOUBLE SIGNATURE: the member's key signed two different blocks for one
    view. Without the file the next start halts again and writes it anew. What
    becomes of the key is decided by the chain's owner.
  - OWN EXECUTION DIFFERS: the member's own execution refused a committed block,
    also when it was checked again. The block that differs can be its parent; the
    file has the results side by side. The cause has to be found first, and the
    usual way on is a new datadir. Without the file the member signs nothing until
    it has executed that block itself, and halts again if it refuses it again. A
    snapshot from above the block does not help the old datadir: the log says then
    that the block "is not executed here", and the member stays silent. In a new
    datadir from such a bundle the member's old state is not there; the member
    starts as one with a lost record. The member signs nothing from the moment on
    in which it knows that a block it refused is committed, also before it has
    halted and after a restart, until it has executed the block. The log says that
    the block "is not executed here", or "could not be checked again yet" while
    there is no verdict. If the fault was a passing one, the member takes the block
    and goes on without a restart. A refused block that nobody commits silences the
    member only while blocks are committed above the last one that it has, and it
    cannot tell yet whether they build on the refused one. The log says then that
    the refused blocks "could not be compared with the committed ones". That ends by
    itself when the missing blocks or headers are here: look at the connections and
    at how far the member is behind.

  For all of them: keep the file and the datadir as they are, start nothing else
  with this member's key, on no other datadir either, and report it. Nobody moves,
  edits or deletes the file without the coordinator's written word.
- With `N42_SEPARATE_VOTE_DB=1`, a log line with "STOPPED: the end of the abstention
  is in chaindata" means that a write into the vote store failed. The process
  signs nothing any more. Look at the disk first, then start the node again.
- The first message with the member's signature that is not in its record does not
  halt it: the member waits for a commit above the view of that message. The log
  line has the words "this key has signed elsewhere; look for a second process or a
  copied directory" and the view. Look for it at once. A floor given before does not
  count any more: remove the flag. While the member waits, a start with any floor
  is refused.
  A valid certificate that has this member among its signers counts like the message;
  the line then says "in a certificate".
- A start that is refused with "the note of an own message signed elsewhere is not
  readable" means that the consensus database is damaged. Leave the datadir as it
  is, start nothing else with this member's key, and report it.
- Never start an older version on a data directory whose member waits, abstains or
  is halted.
- While that file is there, a start with `--consensus.vote-floor 0` or
  `--consensus.first-start-head` that would end the member's abstention is refused,
  and nothing is written. Without the flag the member starts halted. A member
  with its own vote record starts halted also with a flag that was left in the
  command, unless it waits above an own message.

Rules for a validator (`--engine.miner`):

- No `--ws`.
- Do not put `eth` on any externally bound API (HTTP or otherwise). Bind HTTP
  to `127.0.0.1`. IPC stays same-user.
- A validator is refused without a persistent `--data.dir` and keystore
  (internal/node/profile1_startup.go:108-131). The cutover notes give the same
  reason: a minedBlock subscriber that never read could stall a validator on
  47dfc73a (OPERATORS_CHAIN94_CUTOVER.md:337).

The follower may run `--ws --ws.addr 127.0.0.1`. WebSocket on the follower is
where the log and head subscriptions of section 3 are served.

The rule "no --ws / no eth on external bind" for validators is stated in
OPERATORS_CHAIN94_CUTOVER.md:337; no code check enforces it and start-up does
not refuse it.

## 3. What changes for an operator

Consensus and execution:

- **P256VERIFY (0x100) input length (EIP-7951).** The precompile now returns
  empty output for any input that is not exactly 160 bytes. Before, shorter
  input was zero-padded and trailing bytes were ignored. Fixed outright, no
  activation height. Resync note: a resync from genesis with the new binary
  could differ at a block that called 0x100 with a non-160-byte input. None is
  known; the dry-run scan of 14,700,762 blocks found no top-level tx to 0x100
  (internal calls not covered). Source: docs/OPEN_ISSUES.md:684-706.
- **Profile-1 view timer is raised above the block interval (operator-visible,
  no flag).** The timer is fixed, not adaptive: with I = `blockIntervalMs`,
  base_eff = max(baseTimeoutMs, ceil(3*I/2)) and
  max_eff = max(maxTimeoutMs, 5*base_eff). Chain 94 (genesis 6000/30000,
  I 8000) gets 12000/60000. The genesis, the configDigest and the genesis hash
  are unchanged, and there is no flag. Why: with 6000 < 8000 the first view of
  every tenure timed out (one timeout per block, one block per 8-view
  tenure). Now a leader commits all 8 views at about 8 s each with no timeout.
  Cost: a dead leader takes 12 s, not 6 s, before the view changes; backoff is
  12/24/48/60 s. Normative across clients via a standard amendment.
  Rolling upgrade: safety is unaffected. While 2 or more of the 4 members still
  run the old binary, the old one-timeout-per-tenure behaviour persists; the
  benefit starts when at most 1 member is old. Upgrade order does not matter.
  Source: params/profile1_predicates.go:82-105 (`Profile1EffectiveTimeoutsMs`),
  internal/consensus/hotstuff/adapter.go:262.
- **Static-jump fusion stays ON**, with a hash guard: the code is checked
  (keccak256 == CodeHash) before a fused view is built, and length plus edge
  bytes on every cache hit. A failed check logs an error and runs unfused.
  Counter `n42_evm_fused_view_hash_mismatch_total`
  (internal/metrics/evm_metrics.go:62). **If it is ever non-zero, report it.**
  Source: docs/OPEN_ISSUES.md:708-760.
- **HotStuffState gains an additive key `follower_commit_qc`**, written only by
  a keyless follower, so it can serve its tip's CommitQC. It is a separate key
  from the consensus record `state`, so it is not a vote journal and a
  follower datadir later started with a key still finds no journal (source:
  internal/consensus/hotstuff/follower_commit_qc.go:15-23). Old binaries
  ignore it: at 47dfc73a the key does not exist and persistence.go reads only
  the single `state` key and has no table scan. The rule in section 1 still
  holds.

- **Memory.** A chain with a gas limit of 480M needs 8 GB of memory a member and
  `GOMEMLIMIT` set; at 30M nothing changes. The bodies that one member holds are
  bounded by 8 times the longest block its gas limit allows
  (params/profile1_block_bytes.go).

Start-up refusals (the process exits with an error; nothing is written):

- `parallel_evm` (Block-STM) on Profile 1 (profile1_startup.go:64, 134-146).
- `ancient_db` (freezer) on Profile 1 (profile1_startup.go:61-62).
- A manifest-less Profile-1 datadir started with a built-in `--chain` name:
  use `--chain private` (node.go:306).

RPC and log behavior:

- `eth_getLogs` topic filters work: JSON filter topics are kept byte for byte
  (52cb077b).
- P1 bloom gate: under deferred execution, block N is gated by header N+1's
  bloom (01f6242a).
- Commit-time log events on HotStuff: logs are announced once, at commit, from
  the stored receipts, strictly ascending, never duplicated, never
  `removed:true`. Followers now get log subscriptions and filter polls.
  Nothing replays across a restart: a new subscriber sees logs committed after
  it subscribed. Blocks made canonical by replay, snapshot import, or the
  engine API never get events (eth_getLogs serves them). Source:
  internal/commit_logs.go:8-76.
- `logIndexedFrom` marker: the log index covers blocks at or above the marker.
  On an upgraded datadir the marker is set once, at the first live block the
  new binary writes (internal/blockchain_write.go:371;
  rawdb.MarkLogIndexedFrom). History below the
  marker, or everywhere when there is no marker, is served by a bounded
  receipt scan: results capped at `maxLogResults` 10000
  (internal/api/filters/filter.go:34) and the span at 10000 blocks
  (`maxFilterBlockRange` = 10000, filters/api.go:383). Replay-written
  history is scanned; replay now writes the index and marker for new replays
  (fix/replay-writes-log-index, 94f3467d).
- A CP1 (snapshot-installed) node returns **-32010** ("block below the
  snapshot") for blocks below its pivot, for range queries
  (`gateRangeStart`, internal/api/filters/api.go:576) and for blockHash queries
  (`gateBlockHash`, api.go:590). Headers exist below the
  pivot but bodies and receipts do not, so an empty `[]` is never returned
  for that window.
- `--rpc.maxfilters` (default 10000; 0 keeps the default): caps installed
  polling filters. `eth_newFilter`, `eth_newBlockFilter` and
  `eth_newPendingTransactionFilter` return "too many filters installed" at the
  cap (cmd/n42/cmd.go:221, filters/api.go:52-57, 97).
- `newHeads` and `eth_newBlockFilter` no longer skip heads: a gap is
  backfilled up to 1024 heads (filter_system.go:56); a
  larger gap is logged and left.
- `minedBlock` subscription: bounded and lossy. Each client has a 16-entry
  queue; a full queue drops that notification (counted); after 64 consecutive
  drops the subscription is torn down. A client that does not read is
  disconnected, not waited for (internal/api/mined_block_sub.go:14-25).
- Event-send liveness: publishers use `TrySend` (never blocks on a subscriber);
  one stuck subscriber can no longer stall commits, the miner, or the head
  feed. Source: modules/event/v2/event.go:106-132 and the commit announcer
  goroutine above.

## 4. Expected logs and metrics

At start on Profile 1: every node (validator and follower) logs, once, at Info
(adapter.go:262), msg "HotStuff Profile-1 view timer" with
genesisBaseTimeoutMs 6000, genesisMaxTimeoutMs 30000, blockIntervalMs 8000,
baseTimeoutMs 12000, maxTimeoutMs 60000. Any other baseTimeoutMs means the wrong
binary. A validator logs the vote-floor warning (see section 5) when it has no
journal; follower and validator log the usual HotStuff view/commit lines (the
cutover notes list them at OPERATORS_CHAIN94_CUTOVER.md:247-259). New in
steady state: a leader commits its 8 views without a view timeout per block.

- Fusion guard error log with the mismatch counter: should never appear.
- Commit announcer, all at Warn, all start with
  "commit logs:" (commit_logs.go:189-250): "too many blocks committed since the
  last announcement; announcing only the newest", "canonical rewrite deeper
  than the announced window", "committed lineage has no header", "reading the
  committed lineage failed", "reading receipts failed; block's logs not
  announced", "no receipts for a committed block". None is expected in steady
  state.

Metrics to watch (Prometheus, port 6060 by default via `--pprof`):

| Metric | Expected | Where |
|---|---|---|
| `n42_evm_fused_view_hash_mismatch_total` | 0 | evm_metrics.go:62 |
| `chain_commit_logs_dropped_blocks` | 0; non-zero = a burst over 4096 blocks skipped log events | commit_logs.go:75 |
| `chain_commit_logs_unreadable_blocks` | 0 | commit_logs.go:76 |
| `event_trysend_dropped_total{type=...}` | 0 or small; non-zero = a subscriber was too slow | modules/event/v2/event.go:127 |
| `event_trysend_evicted_total{type=...}` | 0 or small; oldest queued event evicted | event.go:130 |
| `rpc_minedblock_dropped_total` | 0 unless a client lags | mined_block_sub.go:24 |
| `rpc_minedblock_torn_down_total` | 0 unless a client stalls | mined_block_sub.go:25 |

## 5. Upgrade procedure

**First, before anything is stopped or replaced:** search ALL logs of every gov5
member, rotated and archived ones included, for the line

    AM43 abstention ended by signed view reports (V14-1)

The data directory of a member that ever printed it is never started again,
neither by the old version nor by the new one. Stop, keep the directory as it
is, and ask the coordinator: that member comes back only by a written ruling
for it. If a part of a member's logs is missing, say so instead of taking the
search as clean. For example, for one member:

    find <datadir>/log <archived logs> -type f | wc -l     # must not be 0
    find <datadir>/log <archived logs> -type f -print0 | xargs -0 zgrep -l 'abstention ended by signed view reports'

By default the node keeps ten old log files, for 30 days. So also compare the
time of the oldest line with the member's first start on this data directory,
and look for gaps between the files: if the logs do not cover the whole time,
the search is not clean. zgrep reads plain and gzip files only; saved console
output counts as a log too.

**Ruling: all members in ONE maintenance window.** Close the chain to the
public (RPC and transaction intake) first. Stop every member and the follower,
upgrade them all to the new pin, then start them all. Reopen only after every
member runs the new pin and the head advances on all of them. Do not run a
mixed old/new member set as a steady state:
- the old pin's split shapes (the 0x0302 call, the P256VERIFY input-length
  rule) stay live while any old member runs;
- old members keep the 6 s / 30 s timer, which drags liveness (AM45, section 3).

A rolling, node-by-node order (one validator down at a time, so 3 of 4 keep
quorum, checking the head after each node) is ONLY the rehearsed fallback. Use
it when a single member must be redone inside the window, not as the plan.

A member that has started with a floor is upgraded only after its record shows a
signature of its own above that floor, and such members one at a time. Before
that the newer version may make it wait for a commit of the others, and if more
than f members wait together nobody can make one.

Each member goes through the steps below, inside the window.

1. **Stop the old process.** Find the real node pid (not a wrapper script):
   `pgrep -af '/n42 '` and `ls -l /proc/<pid>/exe` must point to the 47dfc73a
   binary. Send SIGTERM to that pid and wait for exit. Confirm nothing
   still holds the datadir (`lsof +D <datadir>` or no `n42` process).
2. **Archive the logs** before anything else: copy `<datadir>/log/` and any
   stdout capture out of the datadir. Do not delete or move the datadir.
3. **Swap the binary.** Check `sha256sum n42` equals the value in the header and keep
   the old binary file aside. Do not start the old one again after the new
   one has run (section 1).
4. **Start** with the same arguments as before (section 2). No floor is needed
   for a plain in-place restart: a node with its own journal continues from its
   journalled view (docs/REPLAY_V2_PROFILE1.md, "Live continuation"; the flag text at
   cmd/n42/cmd.go:150 says it is for a lost journal and "never lowers a
   journalled floor"). Pass `--consensus.vote-floor` only when starting from a
   snapshot or tail bundle (or with a lost journal and fewer than 2f+1 other
   members up): floor = max(VAT(q+1), F+1), where q is the bundle's highest
   verified certificate view and F is the highest VIEW the key has signed of any
   kind (vote, commit vote, proposal, timeout), read from the key's persisted
   HotStuff state or logs. With a lost record that is not enough: see "A floor for
   a lost record" below. A plain in-place restart of an intact datadir needs
   no floor. A floor goes onto the member's own latest record, or onto the
   common start state of all members: one stopped state, or a bundle of it,
   that all of them start from, as at the cutover. An older copy of one member's
   datadir is a lost record, with or without a floor: do not start it. That
   member gets a new datadir, synced from a peer or made from a bundle, and a
   floor (docs/CHAIN94_OPERATOR_RULES.md, R1).
   A floor below VAT(q+1) is refused
   (internal/consensus/hotstuff/cp1_floor.go:80-87). A key with no journal and
   no floor abstains. The pin still signs timeouts then. Main signs nothing at
   all until it holds a commit of a view above its floor, with the block
   (hotstuff/abstain.go). The floor comes from you. The other members have to make that
   commit. Give the floor once and remove the flag after the first start, also
   for a floor above 0: the record keeps the floor, and a restart needs no flag.
   Lost messages of other members cost a floor from you nothing; a lost one that
   names this member's own key can. While the member waits, the warning "messages
   that name this member's key were dropped unchecked" names the peers that bring
   too many of them. After the alarm "its vote floor does not count any more", work the floor out
   again as "A floor for a lost record" below says before you give it, never
   lower than before; the program cannot tell a flag that was left in from a
   floor worked out again. While the member waits it logs "abstaining, waiting
   for a commit above the floor". If so many members abstain that no commit can
   be made, stop and ask the developers; section 2, on more than f members
   without a usable record, says why. Never go back to an older binary while
   a member waits: an older binary does not keep the wait. Never reuse a key that signed on another
   copy of the datadir. How to read F and q: see "Reading F and q" below.
   Three known limits of main after a restart. They cost a little time or a
   repeated request, need no action, and do not concern the pin:
   - An abstention does not end with a CommitQC of the view the member is
     already locked on by a PrepareQC, unless the commit comes by a timely
     Decide. The next commit ends it.
   - The block of a CommitQC taken back from the record can still be asked for
     after the own chain has passed it, until its import notice.
   - A certificate can stay withheld although its block is here, when the
     committed head lies 256 or more blocks below the applied head.
   A CommitQC found only in the timeout certificate of the record becomes the
   lock and the last committed QC. The member votes on blocks once it has that
   header; if the certificate conflicts with its own chain, it halts.
   The RPC answers only after the state is read. Measured with 8.4 million live
   entries: about 15 seconds for one member started alone, about 40 when all
   members of one machine start together, and about 140 with a program from
   before 2026-12-31. Up to two minutes, or three with an older program, is no
   fault: do not start it a second time.
5. **Check the start-up log** shows the "HotStuff Profile-1 view timer" line
   with 12000/60000 (section 4), then check the head advances. `eth_blockNumber` on 127.0.0.1 twice, a few
   seconds apart; every validator and the follower should reach the same head
   and hash. Confirm in the log that the node is voting (validators) and no
   "BAD BLOCK" appears.
6. **Check `eth_getLogs` on a known log**: query a block range that contains a
   log you know (for example the block of a past contract event) with its
   address and, separately, with its topic; the log must come back. Also check a range below the first
   post-upgrade block (served by scan) and, on a CP1 node, a range below the
   pivot (expect -32010).
7. Check the metrics of section 4 (all zero) and the fusion counter.

### Reading F and q for a rollback or bundle floor

Read them only from a STOPPED node (the datadir must not be open).

F is the highest VIEW the key has signed of any kind. The journal keeps it in
four fields: lastVotedView, lastCommitVotedView, highestTimeoutView and
sealReservedView (the proposal reserve). F is the maximum of the four.

1. Journal votes and the commit certificate. Use the read-only tool, built
   from the pin:
   `go build -tags nosqlite,noboltdb -o n42-consensus-anchor ./cmd/n42-consensus-anchor`
   Then:
   `./n42-consensus-anchor --db <datadir>/chaindata`
   It prints JSON with `lastVotedView`, `lastCommitVotedView`,
   `commitQc.view`, `number` and `blockHash`. It refuses a datadir whose
   QMDB applied head is not the canonical head.
2. Timeouts and proposals. The tool does not print highestTimeoutView or
   sealReservedView. Take them from the node's own log, which also covers
   everything signed after the last start:

       zgrep -ah -e '"msg":"hotstuff: recovering persisted state"' <datadir>/log/n42.log* | tail -1
       zgrep -ah -e '"msg":"view timed out' -e '"msg":"hotstuff: proposal broadcast"' \
         -e '"msg":"deferred vote: block checked' -e '"msg":"suppressing duplicate commit vote"' \
         <datadir>/log/n42.log* | grep -o '"view":[0-9]*' | cut -d: -f2 | sort -n | tail -1

   The first line is the journal as of the last start; it gives all four
   fields. The second is the highest VIEW signed since then.
   F = max(step 1, both lines of step 2).
3. q is the highest verified certificate view of the bundle or datadir you
   start from: `commitQc.view` from step 1 run on that datadir, or the
   `q = <view>` in the bundle's `CP1 init done` line.
   Then: floor = max(VAT(q+1), F+1).

A plain in-place restart of an intact datadir needs no floor (step 4 above).

### A floor for a lost record

In this order:

1. Stop the old process for good, and make sure that no copy of it runs. Read the
   numbers only after that.
2. Read at least 2f+1 OTHER members (7 validators: five). Of each take the higher
   one of its present view and the view that its highest certificate enters. N is
   the highest single value of all that were read, not a view that several of them
   have reached and not the committed view. If fewer than 2f+1 others can be read,
   give no floor: wait, or ask.
3. The floor is at or above all of these:
   - VAT(N), the view after a timeout of N: with a tenure of 8 the next multiple of
     8 above N;
   - N + 8, one leader tenure;
   - one above every view found for the key itself, in any record, log or message
     ("Reading F and q" above, and the messages that the other members logged);
   - every floor ever given to the key;
   - the view entered, if the member ever entered one without a certificate
     (`--consensus.floor-entry direct`).

A higher floor is always safe. It only makes the member wait longer.

To read a running member:

- its present view: the metric `hotstuff_current_view` on its metrics port, or
  `view=` of `hotstuff-inspect -allow-running <datadir>`, whichever is higher;
- what its certificates enter: `hotstuff-inspect` prints `lockedQC=`,
  `committedQC=` and one line `entryCertificate=` for each certificate that it
  entered by. A QC or JC of view v enters v + 1. A TC of view t enters VAT(t), or
  the view after its highQC if that is higher.

Example with 7 validators: the others show 9, 10, 10, 16 and 12. N is 16, VAT(N)
and N + 8 are 24. If the log of the lost member shows a Timeout in view 30, the
floor is at least 31.

## 6. Open issues to know

All in docs/OPEN_ISSUES.md:

- "P256VERIFY (0x100) accepted inputs of the wrong length -- FIXED outright"
  (line 784): resync-from-genesis residual.
- "Static-jump fusion: two invariant caveats" (line 808): fusion ON for the
  cutover; fallback fix/p1-fusion-switch e86e96a2 not merged; report any
  non-zero mismatch counter.
- "Gossip relay of pool-refused transactions" (line 700): accepted known gap.
- "SetCode (type-4) transactions and the pool journal" (FIXED in the pin:
  a pooled type-4 survives a restart), "eth_sendTransaction with an authorizationList is not tested end
  to end" (line 728), "No end-to-end test of the serial fallback after
  ErrParallelNotApplicable" (line 739).
- "Frozen-body codec still stores uncovered tx types as protobuf" (line 751).
- "Round-7 code eviction: lag walk and full-sweep fallback untested" (line 772).
- "Falcon-512 signature verification is forgeable" (line 107): do not enable
  `PQPrecompilesTime`.
- "Node shutdown closes the DB while an import is in flight" (line 684): a
  BAD BLOCK line at shutdown can be this, not corruption.

## Claims not verified

- The start commands come from the cutover notes and mxl.sh (the chain-4352
  and mxcp1L rehearsal flag set); I did not check them against a live chain-94
  host. Datadirs were not opened.
- "No --ws / no eth on external bind" for validators: operator rule only.
- A byte-identical rebuild with a plain `go build`: not tested; use the copied
  binary.
- The pin's rehearsal on chain 4352 is still running; sha and log line are
  confirmed after mxup step 2.

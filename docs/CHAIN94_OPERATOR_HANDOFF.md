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
- This is about new datadirs for all members at once, not about one member that
  lost its datadir. A new chain whose members only waited has signed Timeouts, and its old
  timeout certificates still verify. To start it again with new datadirs, give
  all members one common floor above every view that any of them reached or
  timed out in. **This is safe only if no key ever cast a vote (Round 1 or
  commit; a sent proposal is a Round 1 vote) on this genesis.** If any key voted, or nobody can prove that none
  did, make a new genesis: new datadirs throw all locks away, and a floor does
  not replace a lock.
- With one vote store, a Timeout in view 1 leaves no other trace in the
  datadir, so floor 0 is given once, at the first start, and then removed. For
  the stronger guarantee on a new chain, set `N42_SEPARATE_VOTE_DB=1` from the
  first start: then the record has two copies.
- Without a vote record, a floor is refused when it is not above the highest
  view of the stored blocks. That view is only the least that is known. The
  floor must be above every view the key may have signed. A follower that
  becomes a validator gives a floor above its head.
- A validator with a floor sends no view report until it holds a certificate
  that enters its floor or a later view. A validator that lost its record
  needs reports from 2f+1 others, so it gets no floor from them while f or
  more of the others are silent or down (4 validators: one; 7: two). It then
  needs an operator floor.
- A stalled chain alone does not silence its validators: each holds the
  certificate by which it entered the stalled view. A running validator is
  silent only when it abstains, has a floor it has not passed, restarted in a
  view above its certificates and signed there (before or after the restart),
  stopped signing after a failed restore check, or is halted by a conflicting
  commit (also after a restart with the halt file).
- After a halt by a conflicting commit: The member stays halted; keep the
  directory and the evidence file as they are and wait for the owner's written
  word.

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
   journalled view (docs/REPLAY_V2_PROFILE1.md:372; the flag text at
   cmd/n42/cmd.go:150 says it is for a lost journal and "never lowers a
   journalled floor"). Pass `--consensus.vote-floor` only when starting from a
   snapshot or tail bundle (or with a lost journal and fewer than 2f+1 other
   members up): floor = max(VAT(q+1), F+1), where q is the bundle's highest
   verified certificate view and F is the highest VIEW the key has signed of any
   kind (vote, commit vote, proposal, timeout), read from the key's persisted
   HotStuff state or logs. A plain in-place restart of an intact datadir needs
   no floor; the floor is only for a start from a bundle or a copied datadir. A floor below VAT(q+1) is refused
   (internal/consensus/hotstuff/cp1_floor.go:80-87). A key with no journal and
   no floor abstains. The pin still signs timeouts then. Main signs nothing at
   all until it is given a floor, or until it has collected one from view
   reports and holds a commit of a view above it, with the block
   (hotstuff/abstain.go). While it waits it logs "abstaining, waiting for a
   commit above the collected floor". If so many members abstain that no commit
   can be made, only operator floors help. A rollback to the pin during such a
   wait weakens it: the pin reads the record, but signs timeouts again and takes
   the floor from reports alone. Never reuse a key that signed on another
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

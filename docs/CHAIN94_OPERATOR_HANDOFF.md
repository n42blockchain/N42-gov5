# Chain 94 operator handoff: 47dfc73a to the new pin

Audience: the operator moving chain 94 (Profile 1, HotStuff, 4 validators and
one follower) from the old binary 47dfc73a to the new pin.

- Pin: `<PIN_SHA>`
- Binary sha256: `<BIN_SHA256>` (both filled in after the mxup rehearsal)

Verified against origin/main 62797997. Items marked **(pending merge)** exist
only on an unmerged branch (fix/getlogs-deferred-bloom, fix/event-send-nonblocking,
fix/logs-followups, fix/replay-writes-log-index) and apply only if the pin
contains them. Check with `git merge-base --is-ancestor <branch> <PIN_SHA>`.
"source" notes are file:line at origin/main unless a branch is named.

## 1. Build

```
GOTOOLCHAIN=local CGO_ENABLED=1 go build -tags nosqlite,noboltdb -o n42 ./cmd/n42
sha256sum n42        # must equal <BIN_SHA256>
```

- Build tags `nosqlite,noboltdb` are the project default (Makefile:37-39 builds
  with `-tags $(BUILD_TAGS)`); CGO is required for MDBX and libsecp256k1.
  go.mod:3 pins `go 1.26.8`, so `GOTOOLCHAIN=local` needs a local Go that old.
- The Makefile adds `-trimpath -buildvcs=false` and git ldflags. A plain
  `go build` as above will NOT be byte-identical to a `make n42` binary. Build
  the way the rehearsal built it, then compare the sha256.
- **Never start an older binary on a datadir the new one wrote.** The new
  binary writes keys and markers the old one does not know (section 3), and a
  Profile-1 datadir is not safe to roll back by binary swap. Keep a copy of
  each datadir from before the first new-binary start if you need a way back.

## 2. Start commands

The new pin does not change any start flag from 47dfc73a. No flag is added that
a validator or follower must pass; `--rpc.maxfilters` (section 3) is optional.

Documented commands (none is chain-94 specific; reuse the ones you ran under
47dfc73a unchanged):

- Validator arguments: docs/QS_FLEET_DEPLOYMENT.md:149-157
  (`--engine.miner --engine.etherbase <addr>`, `--http --http.addr 127.0.0.1
  --http.port ... --http.api eth,web3,net`). That is the qs fleet, not chain 94.
- Profile-1 datadirs run only from their stored config: start with
  `--chain private` (source: internal/node/node.go:305).
- `--consensus.vote-floor`: cmd/n42/cmd.go:150. Only for a restart that has to
  supply a floor (section 5).

Rules for a validator (`--engine.miner`):

- No `--ws`.
- Do not put `eth` on any externally bound API (HTTP or otherwise). Bind HTTP
  to `127.0.0.1`. IPC stays same-user.
- A validator is refused without a persistent `--data.dir` and keystore
  (internal/node/profile1_startup.go:108-131).

The follower may run `--ws --ws.addr 127.0.0.1`. WebSocket on the follower is
where the log and head subscriptions of section 3 are served.

UNVERIFIED: no document or code check in the repo enforces "no --ws / no eth
on external bind" for validators. It is an operator rule; start-up does not
refuse it. docs/cli/cli.md:47-49 shows `--ws` default off and `--ws.addr`
default `127.0.0.1`.

## 3. What changes for an operator

Consensus and execution:

- **P256VERIFY (0x100) input length (EIP-7951).** The precompile now returns
  empty output for any input that is not exactly 160 bytes. Before, shorter
  input was zero-padded and trailing bytes were ignored. Fixed outright, no
  activation height. Resync note: a resync from genesis with the new binary
  could differ at a block that called 0x100 with a non-160-byte input. None is
  known; the dry-run scan of 14,700,762 blocks found no top-level tx to 0x100
  (internal calls not covered). Source: docs/OPEN_ISSUES.md:684-706.
- **Pacemaker timer is no longer adaptive on Profile 1.** The base is the
  genesis `baseTimeoutMs`, fixed. After a restart the first timer is that base.
  Source: internal/consensus/hotstuff/engine_profile1.go:59-62,
  pacemaker.go:103-117.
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

Start-up refusals (the process exits with an error; nothing is written):

- `parallel_evm` (Block-STM) on Profile 1 (profile1_startup.go:134-146).
- `ancient_db` (freezer) on Profile 1 (profile1_startup.go:61-62).
- A manifest-less Profile-1 datadir started with a built-in `--chain` name:
  use `--chain private` (node.go:305; merged as 9608e6c1).

RPC and log behavior **(pending merge)**; all of the following is on the
branches only:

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
  internal/commit_logs.go:12-75 on fix/event-send-nonblocking.
- `logIndexedFrom` marker: the log index covers blocks at or above the marker.
  On an upgraded datadir the marker is set once, at the first live block the
  new binary writes (internal/blockchain_write.go:370 on
  fix/getlogs-deferred-bloom; rawdb.MarkLogIndexedFrom). History below the
  marker, or everywhere when there is no marker, is served by a bounded
  receipt scan: results capped at `maxLogResults` 10000
  (internal/api/filters/filter.go:34) and the span at 10000 blocks
  (`maxFilterBlockRange` = 10000, filters/api.go:332 on fix/getlogs-deferred-bloom). Replay-written
  history is scanned; fix/replay-writes-log-index (94f3467d) makes replay write
  the index and marker for new replays.
- A CP1 (snapshot-installed) node returns **-32010** ("block below the
  snapshot") for blocks below its pivot, for range queries
  (internal/api/filters/api.go:513-520, on main) and for blockHash queries
  (`gateBlockHash`, api.go:587 on fix/logs-followups). Headers exist below the
  pivot but bodies and receipts do not, so an empty `[]` is never returned
  for that window.
- `--rpc.maxfilters` (default 10000; 0 keeps the default): caps installed
  polling filters. `eth_newFilter`, `eth_newBlockFilter` and
  `eth_newPendingTransactionFilter` return "too many filters installed" at the
  cap (cmd/n42/cmd.go:221, filters/api.go:52-57 on fix/logs-followups).
- `newHeads` and `eth_newBlockFilter` no longer skip heads: a gap is
  backfilled up to 1024 heads (filter_system.go:56 on fix/logs-followups); a
  larger gap is logged and left.
- `minedBlock` subscription: bounded and lossy. Each client has a 16-entry
  queue; a full queue drops that notification (counted); after 64 consecutive
  drops the subscription is torn down. A client that does not read is
  disconnected, not waited for (internal/api/mined_block_sub.go:14-25 on
  fix/event-send-nonblocking).
- Event-send liveness: publishers use `TrySend` (never blocks on a subscriber);
  one stuck subscriber can no longer stall commits, the miner, or the head
  feed. Source: modules/event/v2/event.go:106-130 and the commit announcer
  goroutine above (fix/event-send-nonblocking).

## 4. Expected logs and metrics

At start on Profile 1 (existing behavior, unchanged): a validator logs the
vote-floor warning (see section 5) when it has no journal; follower and
validator log the usual HotStuff view/commit lines. New in steady state:

- Fusion guard error log with the mismatch counter: should never appear.
- Commit announcer **(pending merge)**, all at Warn, all start with
  "commit logs:" (commit_logs.go:180-241): "too many blocks committed since the
  last announcement; announcing only the newest", "canonical rewrite deeper
  than the announced window", "committed lineage has no header", "reading the
  committed lineage failed", "reading receipts failed; block's logs not
  announced", "no receipts for a committed block". None is expected in steady
  state.

Metrics to watch (Prometheus, port 6060 by default via `--pprof`):

| Metric | Expected | Where |
|---|---|---|
| `n42_evm_fused_view_hash_mismatch_total` | 0 | evm_metrics.go:62 |
| `chain_commit_logs_dropped_blocks` (pending merge) | 0; non-zero = a burst over 4096 blocks skipped log events | commit_logs.go:73 |
| `chain_commit_logs_unreadable_blocks` (pending merge) | 0 | commit_logs.go:74 |
| `event_trysend_dropped_total{type=...}` (pending merge) | 0 or small; non-zero = a subscriber was too slow | modules/event/v2/event.go:127 |
| `event_trysend_evicted_total{type=...}` (pending merge) | 0 or small; oldest queued event evicted | event.go:130 |
| `rpc_minedblock_dropped_total` (pending merge) | 0 unless a client lags | mined_block_sub.go:24 |
| `rpc_minedblock_torn_down_total` (pending merge) | 0 unless a client stalls | mined_block_sub.go:25 |

Note the names: the event metrics are `event_trysend_dropped_total` and
`event_trysend_evicted_total`; the minedBlock teardown is
`rpc_minedblock_torn_down_total`.

## 5. Upgrade procedure

Do validators one at a time only if the 4-validator set keeps quorum (HotStuff
needs 2f+1 of 4, so one down at a time); stop and upgrade the follower last or
first at your choice. Check the head after each node.

1. **Stop the old process.** Find the real node pid (not a wrapper script):
   `pgrep -af '/n42 '` and `ls -l /proc/<pid>/exe` must point to the 47dfc73a
   binary. Send SIGTERM to that pid and wait for exit. Confirm nothing
   still holds the datadir (`lsof +D <datadir>` or no `n42` process).
2. **Archive the logs** before anything else: copy `<datadir>/log/` and any
   stdout capture out of the datadir. Do not delete or move the datadir.
3. **Swap the binary.** Check `sha256sum n42` equals `<BIN_SHA256>` and keep
   the old binary file aside. Do not start the old one again after the new
   one has run (section 1).
4. **Start** with the same arguments as before (section 2). No floor is needed
   for a plain in-place restart: a node with its own journal continues from its
   journalled view (docs/REPLAY_V2_PROFILE1.md:372; the flag text at
   cmd/n42/cmd.go:150 says it is for a lost journal and "never lowers a
   journalled floor"). Pass `--consensus.vote-floor` only when starting from a
   snapshot or tail bundle (or with a lost journal and fewer than 2f+1 other
   members up): floor = max(VAT(q+1), F+1), where q is the bundle's highest
   verified certificate view. A floor below VAT(q+1) is refused
   (internal/consensus/hotstuff/cp1_floor.go:82-87). A key with no journal and
   no floor abstains (timeouts only) until given one
   (hotstuff/vote_floor.go:20-30). Never reuse a key that signed on another
   copy of the datadir.
5. **Check the head advances.** `eth_blockNumber` on 127.0.0.1 twice, a few
   seconds apart; every validator and the follower should reach the same head
   and hash. Confirm in the log that the node is voting (validators) and no
   "BAD BLOCK" appears.
6. **Check `eth_getLogs` on a known log**: query a block range that contains a
   log you know (for example the block of a past contract event) with its
   address and, separately, with its topic; the log must come back. On a node
   whose pin includes the log branches, also check a range below the first
   post-upgrade block (served by scan) and, on a CP1 node, a range below the
   pivot (expect -32010).
7. Check the metrics of section 4 (all zero) and the fusion counter.

## 6. Open issues to know

All in docs/OPEN_ISSUES.md:

- "P256VERIFY (0x100) accepted inputs of the wrong length -- FIXED outright"
  (line 684): resync-from-genesis residual.
- "Static-jump fusion: two invariant caveats" (line 708): fusion ON for the
  cutover; fallback fix/p1-fusion-switch e86e96a2 not merged; report any
  non-zero mismatch counter.
- "Gossip relay of pool-refused transactions" (line 600): accepted known gap.
- "SetCode (type-4) transactions cannot be read back from the pool journal"
  (line 615), "eth_sendTransaction with an authorizationList is not tested end
  to end" (line 628), "No end-to-end test of the serial fallback after
  ErrParallelNotApplicable" (line 639).
- "Frozen-body codec still stores uncovered tx types as protobuf" (line 651).
- "Round-7 code eviction: lag walk and full-sweep fallback untested" (line 672).
- "Falcon-512 signature verification is forgeable" (line 7): do not enable
  `PQPrecompilesTime`.
- "Node shutdown closes the DB while an import is in flight" (line 584): a
  BAD BLOCK line at shutdown can be this, not corruption.

## Claims not verified

- Exact validator/follower chain-94 command lines: not documented in docs/.
- "No --ws / no eth on external bind" for validators: operator rule only.
- F in max(VAT(q+1), F+1): F is not defined in the repo docs read.
- A byte-identical rebuild with a plain `go build`: not tested.

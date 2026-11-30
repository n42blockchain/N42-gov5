# Range catch-up pipelining (design, not implemented)

Status: design only (2026-11-29). Branch `perf/catchup-pipe` from main 27664d6a.
Scope: range catch-up of blocks below a verified CommitQC anchor. The live path is unchanged.

## 1. Where we start (CU1, main, 10,799 blocks, ~1,150 tx/block)

| phase (ms/block)           | main  |
|----------------------------|-------|
| header + recovery + body   | ~1.8  |
| exec                       | 6.69  |
| state root (QMDB)          | 2.62  |
| block write                | 25.86 |
|  - MDBX commit             | 10.76 |
|  - chgset (sets 4.66 / hist 4.04 are inside) | 4.66 + 4.04 |
|  - receipts                | 3.45  |
|  - state (CommitBlock)     | 1.67  |
|  - qmeta / qflush          | 1.57 / 1.44 |
| total, serial              | ~37-38 (26.3 blk/s) |

Every phase runs on one goroutine, one block at a time:
`insertCatchUpBlocks` (internal/sync/bad_blocks.go:43) -> per block `InsertChain` ->
`insertChain` (internal/blockchain.go:2088; per-block loop 2400-2602) -> `evmRecord`
(2468) -> early `executedHook` (2579) -> `writeBlockWithState` (2587;
internal/blockchain_write.go:152, one `ChainDB.Update` at 230) -> sync calls
`NotifyBlockImported` (bad_blocks.go:76).

## 2. Reuse findings

### 2.1 The ordered lag writer and the ahead execution exist, but NOT on main

The live "execute the child while the parent is written" mechanism is on `qs/5m-int`
(3b9764cf; also qs/replan, qs/r50a-writer-decouple). It was never merged into gov5 main
(`git grep lagWriteHandOff origin/main` is empty; merge-base c2735f76, main has 289 commits since,
5m-int 561). It cannot be cherry-picked; the pieces below are ported, not merged.

On qs/5m-int:

- `internal/lag_writer.go:42-85` -- the rules: one write in flight; memory first (tree and
  published post-state updated on the import goroutine); **imported = durable** (consensus hook
  only after the write committed, 990-1026 `lagNotifyLoop`/`lagReported`); fast path only for the
  in-flight block's child; restart = the block's rows are one MDBX tx; failure = reload tree,
  drop pipeline, re-queue.
- `lag_writer.go:525-595` `qmdbFlushRows` -- `FlushTo` into a row buffer, replayed inside the
  write tx (`blockchain_write.go:752` on 5m-int). Port verbatim.
- `lag_writer.go:681-712` -- **capture invariant (r95a)**: block N's rows must be captured
  *after* write N-1 committed (`CommitFlushed`) and N-1's window was evicted, because the tree
  has ONE staged flush cursor, ONE staged dead-row list, and FlushTo writes every resident twig.
  Capturing N before joining N-1 overwrites the staged slot and loses re-queues on abort.
  This is the binding constraint of the design (section 4).
- `lag_writer.go:713-835` `lagWriteHandOff` -- join previous write, FlushTo(buffer), TakeUndo,
  Root, start writer goroutine. `849-895` `runLagWrite`. `906-939` `joinLagWriteMode`
  (CommitFlushed + EvictFlushed on the importing goroutine after durability).
  `941-961` `recoverLagWrite` (AbortFlushed, TakeUndo, `LoadFrom` reload in a fresh tx, clear
  read-through cache, reset pipeline, re-queue).
- `lag_writer.go:596-618` `lagWriteUsable` -- eligibility: QMDB only, commit-only canonical
  rule, no JMT/BMT/Verkle/MPT/LtHash, no snapshot tree, no layered cache, block executed on the
  live tree, `FlushPersistsAll` (no MDBX-backed index, no history store).
- `lag_writer.go:641-655` `lagWriteFastReady` -- child may run iff `LastUndo()==nil` and the
  live tree root equals the in-flight block's root (skips marker-based `unwindForReimport` /
  `ensureQMDBTreeAtParent`, which read the durable marker one block behind).
- `lag_writer.go:1039-1066` `pendingHeader`/`readHeaderOrPending`, `lag_gate_applied.go:83`
  `pendingExecutedResult` -- the in-flight block's header and executed result visible to the
  child's import.
- `lag_pipeline_exec.go:35-80` (design), `493-520` `lagPipeHook` (publish the PostState at the
  root hook), `720-880` `runAhead`: the child executes on
  `LayerPostStates([parent PostState], PlainStateReader(RO tx at N-1))`, with
  `ibs.SetPostStateLayers` so the parallel processor's per-worker readers layer the same snapshot.
- 5m-int `blockchain.go:2230` (others join the write), `2611-2690` (fast path), `2853-2866`
  (hand-off instead of `writeBlockWithState`).
- Limit on 5m-int: the child's overlap needs deferred depth >= 2 (`lagWriteFastCandidate`);
  profile 1 runs depth 1, so on main the child's `checkDeferredHeader` needs N's executed result
  from memory (see 3.4).

### 2.2 What main already has and we reuse directly

- **State overlay**: `modules/state/post_state_reader.go` -- `PostState` (36 `CapturePostState`,
  immutable snapshot of a finished block's dirty set using the root walk's rules), 121
  `NewPostStateReader`, 198/215 `PostStateLayers`/`LayerPostStates`, 228 `SetPostStateLayers`.
  In production use by the miner's chained build (`internal/miner/worker.go:1823-1860`: a build
  on an own unwritten parent reads RO tx + layered PostStates) and the parallel processor's worker
  readers (`internal/parallel_processor.go:376-394, 984`). Bugs found and fixed there (35zr,
  35zt empty-account rule, 35zu/35zx worker readers) are already in.
- **QMDB staged flush**: `modules/state/commitment/qmdb_root_computer.go` 626 `FlushTo` (stages
  cursor), 650 `CommitFlushed`, 664 `AbortFlushed`, 809 `EvictFlushed`, 346/352
  `LastUndo`/`TakeUndo`, 409 `LoadFrom`. The serial write already calls Commit/Evict/TakeUndo
  only after the tx commits (blockchain_write.go:652-662). Missing on main: `FlushPersistsAll`
  (5m-int: `mdbxIdx == nil && histStore == nil`); add it. The node never calls `UseMDBXIndex`
  (only internal/replay), so the in-RAM index is the production case.
- **State reads**: `N42_STATE_READ_QMDB` is off by default and profile 1 refuses N42_* overrides,
  so execution reads the plain tables through the RO tx. The live tree is NOT a read source;
  the PostState layer is required.

## 3. Design 2a: depth-1 pipeline inside one catch-up call

### 3.1 Shape

New `BlockChain.InsertChainCatchUpPipelined(blocks, onDurable func(i int))`, used by
`insertCatchUpBlocks` only when the sync pipeline run passed the anchor gate in Enforce mode
(`pipeline_run.go:518-536`, `gate.active`) and `catchUpPipeUsable()` (the 5m-int eligibility
list plus `FlushPersistsAll`). It holds `bc.lock` for the whole call and **drains before
returning**. Hence, unlike 5m-int, no other path (push import, leader write, unwind, peel) can
ever observe an in-flight write: they block on `bc.lock`. No global pending-visibility
(`HasBlock`/`GetBlock` stay durable-only); the pending header/result is passed explicitly to the
child's import through a call-scoped struct.

Per block N (import goroutine, `bc.lock` held):
1. Verify header N+0 (prewarmed BLS), body, senders -- parent lookups through
   `readHeaderOrPending(pending)`.
2. Exec N on `LayerPostStates([post(N-1)] if N-1 in flight, PlainStateReader(roTx))`; roTx is
   opened after write N-2 committed (it is joined before N-1's hand-off), so roTx is at N-2 or
   N-1, and the layer covers exactly the gap. Check: `roTx applied marker == N-1` -> no layer;
   `== N-2` and pending == N-1 -> layer; anything else -> drain and run serially.
3. Root N on the live tree (`SetCold(roTx)`). Guard: before exec, `LastUndo()==nil` and
   `Root()==pending.root` (lagWriteFastReady); the marker-based `unwindForReimport` /
   `ensureQMDBTreeAtParent` run only when nothing is pending.
4. `post(N) = CapturePostState(ibs)` right after the root (before CommitBlock mutates flags).
5. Hand-off: **join write N-1** (wait; on success CommitFlushed, EvictFlushed, then enqueue
   `onDurable(N-1)`), then `FlushTo(&job.flush)`, `job.undo = TakeUndo()`, `job.root = Root()`,
   `job.result = ExecutedResultFor(...)`, start writer goroutine for N.
6. Writer goroutine: the same closure as `writeBlockWithState` (refactored into
   `writeBlockRows(tx, job)` shared by both paths) with the QMDB FlushTo replaced by
   `job.flush.replay(tx)`, and Commit/Evict/TakeUndo left to the join (step 5 of N+1).
7. At the end of the call, or at any barrier: join, `onDurable` for the last block, return.

Critical path becomes max(write N, verify+exec+root+capture N+1 + join overhead) ~ 26-28 ms ->
expected ~36-38 blk/s (+35-45 %), write-bound. See 3.6 for the canonical-commit caveat.

### 3.2 AM35 ordering (no notice before durable)

- The early `executedHook` (blockchain.go:2579, `NotifyBlockExecuted`) is **not fired** in
  pipelined mode. It would run `maybeCommitFromHeaderQC` and the reconfig step on an undurable
  block; the AM35 durable upgrade path (service.go:2195-2211) then skips the header-QC commit,
  so a QC naming an in-flight block would be silently lost. Historical blocks below a verified
  CommitQC have no vote to speed up.
- `onDurable(i)` is called only after block i's write tx committed (join), strictly in block
  order, from a notifier goroutine owned by the sync service (the same concurrency the existing
  `go bc.executedHook(...)` already has against an import holding `bc.lock`); it runs
  `NotifyBlockImported`, whose `BlockApplied` probe reads committed chaindata. The call returns
  only after the notifier drained, so `insertCatchUpBlocks` returns with every notice delivered.
- **Epoch barrier**: today block i+1's header verification follows `NotifyBlockImported(i)`
  because that notice may apply a reconfig (bad_blocks.go:49-60). A pipelined call stops at a
  barrier block (inclusive) -- header's view crosses `EpochManager.IsEpochBoundary`
  (validator.go:533), or the engine reports pending reconfig changes -- drains, returns; the sync
  loop delivers the notice and starts the next call. A header verification failure while
  something is in flight also drains and retries serially once before being reported.
  (CU1: epochLength 10800, one barrier.)
- Canonical moves only via `CommitToCanonical` from the notice (header QC naming a durable
  block). Nothing moves canonical/head inside the pipelined call.

### 3.3 QMDB bookkeeping

- Capture order is r95a's: join(N-1) -> CommitFlushed -> EvictFlushed -> FlushTo(N) into buffer.
  One staged window, one staged dead list at any time; FlushTo(N) sees exactly the cursor and
  residency the serial path sees after N-1 commits, and N+1's appends are made only after the
  capture (N+1 executes after N's hand-off returns).
- Undo: N's undo is taken at hand-off and written by N's tx (`WriteQMDBUndo`, history journal,
  `PruneQMDBUndoBelow`) exactly as today. N+1's undo is then `LastUndo()`, so the existing
  `revertUncommittedQMDBAppends` still peels N+1 alone.
- Cold reads: N+1's root faults evicted entries through roTx; N-1's window is evicted only after
  N-1 is durable and N+1's roTx is opened after that join, so every evicted row is in roTx.
  N's window is not evicted until N commits.
- Root for N+1 is computed over N's state because the live tree holds N's appends (in memory) and
  nothing else (guard in 3.1 step 3).

### 3.4 Deferred execution at depth 1 (profile 1)

Header N+1 carries N's executed result. `checkDeferredHeader` (internal/deferred_execution.go:60)
reads it from chaindata; in pipelined mode `ExecutedResultOfHeader` first consults the call's
pending job (`job.result`, computed from N's receipts/root exactly as the write computes it,
blockchain_write.go:556-583). The write still stores the same row.

### 3.5 Failure draining

- Write N fails: the writer returns the error; the import of N+1 (already executed and maybe
  rooted) joins, sees the failure, **discards N+1** (its PostState, receipts, ibs; its appends
  are on the tree), then recovers as `recoverLagWrite`: AbortFlushed, TakeUndo, reload the tree
  from the store in a fresh tx (`LoadFrom`), clear the read-through cache. Returns index N,
  error -> sync's existing retry. No onDurable for N or later. (Peeling N+1 then N via their undos
  is possible but not worth the risk for a rare path.) A failed reload stays the barrier: the
  call returns the error and the next import refuses to run until a reload succeeds.
- Exec/validation of N+1 fails while N is in flight: join N first (durable -> onDurable(N)),
  then `revertUncommittedQMDBAppends` peels N+1's appends with `LastUndo`, return
  `ErrExecutionInvalid` for N+1 (setBadBlock as today). If the join of N failed, both are dropped
  as above.
- Crash: each block is one MDBX tx as today; head/canonical/floor move only through
  `CommitToCanonical` after a durable notice; a crash leaves store = last committed block, the
  in-memory tree and PostState are gone, restart reloads the tree from the store and catch-up
  re-fetches from the applied head.

### 3.6 The canonical commit becomes a co-bottleneck

perf/catchup-v13 (a1b08fa6) measured the per-block `CommitToCanonical` tx at ~6 ms of MDBX
writer time; today it overlaps the next block's exec. In a write-bound pipeline it competes for
the single MDBX writer, so 2a alone may land at ~31-33 blk/s instead of ~37. Mitigation (2c):
the notifier coalesces -- when several durable notices are queued, deliver each
`NotifyBlockImported` (engine/reconfig) but run the header-QC canonicalization only for the
newest QC (`CommitToCanonical` walks and canonicalizes ancestors, blockchain.go:1505-1555).
Must be covered by the byte-identical test (TxLookup rows of walked ancestors).

## 4. Design 2b: K-block write batching on the same overlay

Same machinery, the job holds K blocks:
- Exec block N+j reads `LayerPostStates([post(N+j-1) ... post(N)] + in-flight batch's posts,
  roTx)`; `PostStateLayers` already supports many layers.
- One FlushTo per batch (after joining the previous batch), so the r95a single-window rule holds;
  K undo records are taken per block (`TakeUndo` after each block's root, kept in the job) and
  written per block in the batch tx, as are receipts, changesets (`Truncate`+`AppendDup` per
  block in order), history, executed result, `PruneQMDBUndoBelow`; the applied marker ends at
  the last block. Final table contents are identical; only intermediate page writes merge.
- One MDBX commit per K blocks (amortizes the 10.76 ms commit and the history/changeset page
  churn of hot keys). Expected write ~12-16 ms/block at K=8, then exec+root (~11 ms) co-bound:
  ~60-70 blk/s (n42-rs 98.4).
- AM35: all K notices after the one commit, in order. Barrier blocks end a batch.
- Failure: any block failing exec ends the batch before it (blocks before it are written in a
  shorter batch); a failed batch write discards the whole batch and the next one's execution,
  reloads the tree (recovery cannot peel K blocks safely once their undos were taken).
- Crash: a batch is atomic; restart resumes at the previous batch end.
- Memory: K PostStates + receipts + bodies (~1-2 MB/block at CU1 sizes).

## 5. Tests to write

1. Equivalence (reuse perf/catchup-v13 b6b71897 `foldTestDump`/`importOne` harness, extended to
   a QMDB + profile-1/deferred genesis, e.g. from internal/profile1_v*_test.go): range-import the
   same chain serially and pipelined (2a; 2b with K=1,3,8), require every chaindata table
   (incl. QMDB entry/twig/leaf/undo/applied, ExecutedResult, TxLookup, changesets, history)
   byte-identical; blocks with contract storage, self-destruct, empty-account system calls, and
   a block that reads a slot the previous block wrote.
2. AM35: a recording notifier asserts each `onDurable(i)` happens after i's tx committed
   (`ReadQMDBApplied >= i` at notice time), in order, and that `executedHook` never fires in
   pipelined mode; sync test (like v13's b3a5f02b) that `insertCatchUpBlocks` uses the pipelined
   path only for anchored runs and the live push path still uses `InsertChain`.
3. Barrier: a chain crossing an epoch boundary with a reconfig imports pipelined; the
   post-boundary block verifies against the new set.
4. Failure: inject a write failure for block N (test hook before commit): N+1 discarded, tree
   reloaded, store at N-1, retry imports to the end with identical tables; inject an execution
   failure for N+1 while N is in flight: N durable + notified, N+1 bad, tree root == N's.
5. SIGKILL (reuse v13 `TestCatchUpFoldCrash` child-process harness): kill the pipelined import
   several times, including inside a write (test hook sleeps in the writer); reopen -> head,
   committed floor, applied marker, TxLookup and QMDB root consistent (tree reload root == stored
   executed result of the applied block); resume to completion; final tables equal the serial
   import's.
6. `-race` on all of the above (writer goroutine vs. import goroutine vs. notifier).

## 6. Risks

- Profile 1 strips N42_* env vars: a default-off env switch cannot be enabled on CU1/S1; the
  switch must be a config/CLI flag (or default on after the tests).
- Canonical-commit contention (3.6) may eat half of the 2a gain; 2c is part of the plan.
- FlushTo-under-pipelining writes possibly different *sets* of resident twig rows than serial
  (same values): final tables identical, write amplification may differ. Covered by test 1.
- CPU: the writer (CommitBlock, changesets) now runs concurrently with Block-STM exec; on 32
  joiner CPUs this is fine, the S1 rig at GOMAXPROCS 16 should be watched.
- Not a safety-gate change: anchor gate, header/QC verification, deferred-result checks, applied
  probe and AM35 all keep their current inputs; only the timing of the write relative to the
  next block's execution changes.

## Coordinator notes (n42-58, 2026-11-29)

- Switches are config flags (A21 local knobs, not genesis fields). They default to OFF until CU1 and AM37 evidence
  exists, and are inert outside anchor-gated range runs.
- Extra 2b test: the anchor QC arrives mid-batch for a block inside a K=8 batch, and the node is asked to vote at
  that moment. It must not vote on any block of a batch that has not committed.

# Blockscout v12 Compatibility (n42 self-chain + eth-el)

**Blockscout target**: backend **v12.1.0** (released 2026-11-24). Supersedes
`BLOCKSCOUT_V11_COMPATIBILITY.md` (v11.2.8); sections 1-3 and 5-7 below are carried over
from it unchanged (the v11 section 4 is replaced by section 4 here).
**Node RPC spec followed**: <https://docs.blockscout.com/setup/requirements/node-tracing-json-rpc-requirements>

**Re-verified 2026-11-29 against v12.1.0 (code reading + unit tests only, no node run).**
No node-side change was needed. One regression test was added (500-call batch).

N42 runs in two modes that share the same RPC handler code but wire it to different
storage backends, so Blockscout must be pointed at the right endpoint per mode:

| Mode | Chain | RPC host | Notes |
|------|-------|----------|-------|
| **n42** | self-chain (HotStuff / PoA / PoS) | `internal/node.Node` startRPC | full RPC, all namespaces |
| **eth-el** | Ethereum-compatible EL | `internal/ethel` public RPC service | per-mode surface gated by `rpccaps` |

---

## 1. Node JSON-RPC methods Blockscout v12 requires

From the Blockscout node-requirements doc, indexing needs:

- **eth_** (block/tx fetching): `eth_blockNumber`, `eth_call`, `eth_getBalance`, `eth_getCode`,
  `eth_getBlockByHash`, `eth_getBlockByNumber`, `eth_getTransactionByHash`,
  `eth_getTransactionByBlockHashAndIndex`, `eth_getTransactionByBlockNumberAndIndex`,
  `eth_getTransactionReceipt`, `eth_getUncleByBlockHashAndIndex`, `eth_getLogs`.
  (Plus `eth_getBlockReceipts` as the fast per-block receipt path.)
- **Internal transactions** — one of:
  - *Geth variant* (`ETHEREUM_JSONRPC_VARIANT=geth`): `debug_traceBlockByNumber` /
    `debug_traceTransaction` with the **callTracer** (Blockscout's default since v5.1.0).
  - *Erigon variant* (`ETHEREUM_JSONRPC_VARIANT=erigon`): `trace_replayBlockTransactions`,
    `trace_block`.
- **Pending transactions**: `txpool_content` (geth/erigon).
- **WebSocket** (recommended): `newHeads` subscription; otherwise Blockscout polls
  `eth_blockNumber`.

---

## 2. n42 mode — status: COMPLETE

All required methods are served by the shared handlers in `internal/api` +
`internal/tracers`, registered in `internal/node/node.go` `startRPC`.

### 2.1 What was added/fixed for v11

- **`trace_` namespace (Parity/Erigon) — NEW** (`internal/tracers/trace_api.go`,
  registered in `tracers.APIs`). Drives the existing `flatCallTracer`
  (`internal/tracers/native/call_flat.go`), which already emits the OpenEthereum flat-trace
  shape. Methods: `trace_block`, `trace_transaction`, `trace_get`,
  `trace_replayBlockTransactions`, `trace_replayTransaction`, `trace_call`, `trace_filter`.
  This unblocks Blockscout's **erigon variant**. (Only the `trace` type is fully populated in
  the replay envelope; `stateDiff` / `vmTrace` return `null` — Blockscout's internal-tx
  indexing requests only `trace`.)
- **`eth_getTransactionReceipt` `blobGasPrice` fix** (`internal/api/api_transaction.go`):
  was a hardcoded `1`; now computed from the block's `excessBlobGas` via
  `transaction.CalcBlobFee`, matching `eth_getBlockReceipts`.
- **`txpool_status` / `txpool_inspect` — NEW** (`internal/api/api_misc.go`): the two
  txpool summary methods that were previously missing.

### 2.2 Already present (verified)

`eth_getBlockReceipts`, `eth_feeHistory`, `eth_maxPriorityFeePerGas`, `eth_getProof`,
`eth_getLogs`, full-tx `eth_getBlockBy*`, `eth_syncing`, `eth_chainId`; the geth
**callTracer** path (`debug_traceTransaction`/`debug_traceBlockByNumber` with
`{"tracer":"callTracer"}`) via the `internal/tracers` service (which wins the `debug`
namespace merge); EIP-1559/4844 receipt & block fields (`effectiveGasPrice`, `blobGasUsed`,
`blobGasPrice`, `withdrawalsRoot`, `withdrawals`, `excessBlobGas`, `baseFeePerGas`, Cancun-gated).

### 2.3 Config (n42)

The RPC namespaces are gated by `--http.api` / `--ws.api` (there is **no** "empty = all"
default — the operator's flag decides). For Blockscout, enable the tracing namespaces:

```bash
n42 --http --http.addr 0.0.0.0 --http.port 8545 \
    --http.api eth,net,web3,txpool,debug,trace \
    --http.corsdomain "https://blockscout.example.com" \
    --ws --ws.addr 0.0.0.0 --ws.port 8546 --ws.api eth,net,web3
```

Blockscout compose env:
- Geth variant: `ETHEREUM_JSONRPC_VARIANT=geth`, `ETHEREUM_JSONRPC_TRACE_URL=http://n42:8545`.
- Erigon variant: `ETHEREUM_JSONRPC_VARIANT=erigon` (uses the new `trace_` namespace).

> Note: the old v9.3.2 doc listed `miner` / `personal` / `rpc` namespaces — those live only
> in the unused `internal/api/router.go` and are **not** registered by the production node
> path; do not rely on them.

---

## 3. eth-el mode — public RPC service

eth-el (execution-layer client, `internal/ethel`) previously exposed only the Engine API
plus a 3-method `eth` stub (`eth_syncing`/`eth_chainId`/`eth_blockNumber`) behind JWT for CL
upcheck — not a Blockscout-facing surface. v11 adds a dedicated **public (non-JWT) JSON-RPC
service** that reuses the same `internal/api` + `internal/tracers` handlers, gated per data
mode by `internal/ethel/rpccaps`.

### 3.1 Feasibility (why reuse works)

eth-el writes blocks through the **standard `rawdb`** schema
(`WriteHeader` / `WriteRawBody` / `WriteCanonicalHash` / `WriteHeadBlockHash` in
`engine_state_adapter.go`), so the `internal/api` block / header / body / transaction /
receipt / log readers work directly over the eth-el DB. State reads
(`eth_getBalance` / `eth_getCode` / `eth_getStorageAt` / `eth_call` / `eth_getProof`) use
eth-el's **hashed-canonical** state (no `PlainState`), so they go through eth-el's own state
reader rather than `state.NewPlainState`.

### 3.2 Per-mode surface (`rpccaps.Serviceable`)

The `rpccaps` matrix is the single source of truth for what each mode can serve; the public
service consults it and returns a clean *"method not available in mode X"* instead of a wrong
answer. Summary (Latest / Historical scope):

| Method class | M0 | M1 | Full | Archive |
|---|---|---|---|---|
| meta / header | yes | yes | yes | yes |
| body / tx-by-index | window | no | yes | yes |
| tx-by-hash | no | no | yes | yes |
| state / proof / EVM (latest) | window | yes | yes | yes |
| state / proof / EVM (historical) | no | no | no | yes |
| receipts / logs (latest) | window | slow | yes | yes |
| receipts / logs (historical) | no | no | no | yes |
| mempool (sendRawTx) | no | no | yes | yes |

**Archive** is the recommended Blockscout backend (full history). **Full** works for
recent-data indexing; historical queries return not-available. **M0/M1** serve only a rolling
window / latest and are not suitable as a general explorer backend.

### 3.3 Status — implemented (`internal/ethel/publicrpc/`)

- **`chain.go`** — read-only `common.IBlockChain` over the eth-el DB (block / header / body /
  tx / receipt / log reads via `rawdb`; write & lifecycle methods inert). `StateAt` builds the
  eth-el state reader so the trace backend can re-execute.
- **`service.go`** — constructs `api.NewAPI(chain, db, engine, …)` + `tracers.APIs`, registers
  `eth` / `web3` / `net` + `debug` / `trace`, installs the per-mode state-reader provider, and
  serves on a public (non-JWT) HTTP port. (The `txpool` + `n42` namespaces are skipped — a read
  node has no mempool; `rpccaps` gates mempool methods anyway.)
- **`gate.go`** — the `rpccaps` capability gate (HTTP middleware): rejects methods the data mode
  cannot serve with a clean `-32601 "not available in <mode> mode"`. Unit-tested (`gate_test.go`).

**Wiring**: `cmd/eth-el` registers the service via `RegisterFactory`; flags
`--publicrpc.enabled` / `--publicrpc.host` / `--publicrpc.port` (default 20015) /
`--publicrpc.mode` (`archive`|`full`|`m1`|`m0`). Built with `-tags …,n42el`.

**Blockscout compose** (eth-el):
```
ETHEREUM_JSONRPC_VARIANT=erigon         # or geth
ETHEREUM_JSONRPC_HTTP_URL=http://eth-el:20015
ETHEREUM_JSONRPC_TRACE_URL=http://eth-el:20015
```

### 3.4 Hashed-canonical state

When the node runs `--hashed-canonical` (reth-2.2 model, no PlainState), the state provider
switches to a hashed reader (reads `HashedAccounts`/`HashedStorage`, hashing the lookup key):

- **Latest / tip** — `state.HashedStateReader`. ✅ `eth_getBalance` / `getCode` /
  `getStorageAt` / `getTransactionCount` / `eth_call` / `eth_estimateGas` at `latest`, and
  `debug_`/`trace_` for the tip block.
- **Historical (Archive)** — `state.HashedHistoricalReader` (`modules/state/hashed_historical.go`).
  ✅ the same methods + `debug_`/`trace_` re-execution at **any** past block. It mirrors
  `PlainState`'s history path exactly — `FindByHistory` over the plain-keyed
  `AccountsHistory`/`StorageHistory` index + `AccountChangeSet`/`StorageChangeSet` — but falls
  back to the tip hashed state instead of the (empty) plain base for keys unchanged since the
  target block. Round-trip unit-tested (`hashed_historical_test.go`). Full mode (latest-only)
  returns a clean *"historical state not available in full mode"*.

Block/tx/receipt/log methods work at any height regardless of state mode (rawdb).

**Follow-ups**:
1. **Historical-scope gating.** The gate checks `Latest` scope; for `Full`, historical state/log
   queries slip through as `Latest` rather than being rejected. Refine with block-param scope
   detection.
2. **Live validation** against a real eth-el archive datadir (`E:\n42-archive-test`): confirm
   balances/logs/traces at latest and a historical height.

---

## 4. Changes since v11.2.8 (v12.0.0 and v12.1.0) and verification

| Blockscout change | Release / PR | Node impact | gov5 status |
|---|---|---|---|
| JSON-RPC HTTP batches chunked to `ETHEREUM_JSONRPC_HTTP_BATCH_SIZE` (default 500) | v12.0 / #14319 | Requests of up to 500 calls | **OK.** `jsonrpc.maxBatchSize` = 1000 (`modules/rpc/jsonrpc/json.go:47`), request body cap 32 MiB (`http.go:46`), no response-size cap, batch calls run concurrently (`handler.go` `runBatchCalls`, `N42_RPC_BATCH_CONCURRENCY`, default 8), answers in request order. Test: `TestServeHTTP_Batch500` (plain and gzip, checks 500 ids/results in order). Over-limit: `json_cov_test.go` (maxBatchSize+1 rejected). |
| Gzip request bodies for heavy methods (debug_*, trace_*, eth_getBlockReceipts) on by default: `ETHEREUM_JSONRPC_HTTP_REQUEST_COMPRESSION_HEAVY_METHODS_ENABLED=true`; `..._ALL_METHODS_ENABLED` (default false) gzips everything; `ETHEREUM_JSONRPC_HTTP_GZIP_ENABLED` deprecated; Tesla compression now has a required `max_body_size` (#14484) | v12.0 / #12997, #14484 | Server must accept `Content-Encoding: gzip` requests | **OK.** `modules/rpc/jsonrpc/http.go` `gzipRequestBody` (commit 45913a6d; accepts gzip and x-gzip, case-insensitive, 32 MiB limit on decoded size, 400 on a broken stream). Test: `TestServeHTTP_GzipRequestBody` (single, batch, broken). Works for the all-methods mode too: the decode is method-independent. Responses are not compressed unless the client sends `Accept-Encoding`; Blockscout does not require it. |
| Ignore EIP-7708 system-address Transfer logs when indexing ERC-20 token transfers | v12.1 / #15042, #15101 | Indexer drops logs with address `0xffff...fffe`, topic0 Transfer, two address topics, no topic3. Reads them through the usual eth_getLogs / receipt logs path. No new RPC method, no new receipt field. Known upstream gap (#15043): addresses seen only as recipients of such logs may go unindexed when internal-transaction fetching is off | **OK.** gov5 emits exactly that shape: `internal/vm/eips_amsterdam.go` (`TransferLogAddress` = `0xff..fe`, topics `[Transfer, from, to]` left-padded, 32-byte amount data, appended with `ibs.AddLog`, so they appear in receipts, `eth_getBlockReceipts` and `eth_getLogs` like any log, with normal logIndex). Vector: `internal/testdata/profile1/vectors/V10/eip7708_transfer_logs.json`, test `TestProfile1VectorV10`. Keep internal-tx tracing ON (callTracer / trace_*) so recipients of transfers still get indexed. Only active at the Amsterdam fork; before it nothing changes. |
| Logs filter by topics optimised, redundant tx preload removed in getLogs | v12.1 / #15124, #15029 | Blockscout-side | n/a |
| Core proxy methods (`eth_getCode`, `eth_getTransactionCount`, `eth_call`) can be disabled; extended `/api/eth-rpc` proxy methods; eth_call revert vs RPC-error distinction; batched eth-rpc error handling | v12.0 / #14495, #14407, #14747, #14718 | Blockscout API forwards to the node's standard eth_ methods | **OK.** Standard methods already served; eth_call reverts return error code 3 with `data` (revert bytes), the shape the proxy tells apart from RPC errors. |
| Hot contracts off by default, indexer fetcher disable flags, token metadata max size, OTP 29 / Elixir 1.20.5 | v12.1 | Blockscout-side | n/a |

**New RPC methods or params required by v12.x: none found** in the v12.0.0 / v12.1.0 release notes or
in #14319 / #15042. The method set in section 1 is unchanged. #15019 ("missing log fields
preparations") is mentioned without detail; gov5 already returns `blockHash`, `blockNumber`,
`blockTimestamp`, `transactionHash`, `transactionIndex`, `logIndex`, `removed` on logs.

**Operator notes.** Lower `ETHEREUM_JSONRPC_HTTP_BATCH_SIZE` only if a trace batch times out; the
section 6 indexer settings still apply. The v11 note that a batch runs serially is obsolete: batches now
run concurrently (section 6).

**Not verified** (no node was started): live indexing of an Amsterdam chain with Blockscout v12.1,
and the `eth_call` revert encoding against Blockscout's proxy code beyond the shape above.

---

## 5. Regression guard

`internal/tracers/blockscout_surface_test.go` asserts that every method in the
table in §1 is still exported, reading the real registration tables — the same
`api.Apis()` and `tracers.APIs()` calls `node.go` assembles its RPC surface from
— rather than a hand-listed set of service types.

That distinction is the point of the test. This repository already had a guard
against dropping a header field on the protobuf block path, and it did not stop
that path from being reintroduced, because it asserted a property of the codec
instead of a property of the code that calls it. A surface guard that inspects
anything other than what production registers can pass while the explorer breaks.

The test currently sees 117 methods across 7 namespaces and fails with the
offending `namespace_method` names listed when one goes missing.

---

## 6. Catch-up performance on heavy blocks (2026-11-26)

Measured on a copy of the profile-1 S1 scale datadir (3.1k blocks x 1.2k tx),
node GOMAXPROCS 8, with a client replaying Blockscout master's catch-up call
mix and defaults (`/data/blockchain/gov5-work/explorer/loadgen`). Base = main
939fc557, fix = branch `perf/explorer-sync`. Two ranges, numbers agree within 5%.

| Call (Blockscout batch x concurrency) | base | fix |
|---|---|---|
| eth_getBlockByNumber full (10 x 10), cold senders | 38-39 ms/call, 255-262 blocks/s | 21 ms/call, 470-479 blocks/s |
| eth_getBlockReceipts (1 x 10) | 33 ms/call, 297-307 blocks/s (fails with gzip request) | 23 ms/call, 429-441 blocks/s |
| eth_getTransactionReceipt (250 x 10) | 6.5 ms/call, **1.3 blocks/s** | 0.058 ms/call, 140-142 blocks/s |
| debug_traceBlockByNumber callTracer (10 x 4) | 26-29 ms/block (fails with gzip request; no txHash) | 12 ms/block, 331-334 blocks/s |
| debug_traceTransaction callTracer, whole block | 1.36 s/block | 0.87 s/block |
| trace_replayBlockTransactions (10 x 4) | 42 ms/block | 24 ms/block |
| eth_getBalance at height (100 x 10) | 0.042-0.047 ms/call | 0.028-0.035 ms/call |

Fixes: receipts cache + cached-block tx lookup (the per-tx receipt path decoded
the whole block per call), gzip request bodies, concurrent batch calls
(`N42_RPC_BATCH_CONCURRENCY`, default 8), `txHash` in block traces, `logs: []`
in block receipts, full-block gasPrice from the header base fee, cached block
size, parallel sender recovery, no-fmt big hex, responses written without a
second JSON encode.

**Indexer settings for gov5 blocks** (defaults are tuned for small Ethereum blocks):

- `INDEXER_MASSIVE_BLOCK_THRESHOLD=20000` — default 1000 marks every 1.2k-tx
  block "massive"; massive blocks are indexed one at a time by a separate fetcher.
- `ETHEREUM_JSONRPC_RECEIPTS_BY_BLOCK=true`, `ETHEREUM_JSONRPC_MAX_RECEIPTS_BY_BLOCK=20000`
  — one eth_getBlockReceipts per block instead of 1.2k receipt calls (the default
  max of 1000 sends 1.2k-tx blocks back to the per-transaction path).
- `ETHEREUM_JSONRPC_GETH_TRACE_BY_BLOCK=true` — the default per-transaction
  debug_traceTransaction replays the block prefix for every transaction
  (O(n^2): 0.87 s vs 12 ms per block). Or use `ETHEREUM_JSONRPC_VARIANT=erigon`.
- `INDEXER_INTERNAL_TRANSACTIONS_TRACER_TYPE=call_tracer` (geth variant) — the exact
  spelling matters. Blockscout's default is `call_tracer`
  (blockscout v9.0.2 `config/runtime.exs:239`). Any other value that is not `js`,
  `opcode` or `polygon_edge`, e.g. `callTracer`, still sends `{"tracer":"callTracer"}`
  (`apps/ethereum_jsonrpc/lib/ethereum_jsonrpc/geth.ex:224-240`) but skips the
  call-tracer parser, which only runs for the literal `call_tracer` (`geth.ex:398-402`):
  every internal-transaction batch then crashes (`BadMapError`, found by n42-26's
  Blockscout 9.0.2 e2e). Set it explicitly or leave it unset; never `callTracer`.

---

## 7. References

- Blockscout node requirements: <https://docs.blockscout.com/setup/requirements/node-tracing-json-rpc-requirements>
- Blockscout v11 release: <https://www.blog.blockscout.com/new-release-blockscout-v11-0-0/>
- Blockscout v12.0.0 / v12.1.0 releases: <https://github.com/blockscout/blockscout/releases>; PRs #14319, #15042
- eth-el RPC capability matrix: `internal/ethel/rpccaps/caps.go`, `docs/ethel/minimal-client-rpc-capability.md`

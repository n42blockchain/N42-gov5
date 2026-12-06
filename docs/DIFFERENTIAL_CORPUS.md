# Fixed differential corpus

A fixed set of 64 real blocks of the replay source chain plus a list of
adversarial block shapes. Both are inputs to differential checks (guest /
replay engine vs the chain's own state roots). This change contains only the
selection tooling, the committed selection, and the shape specification; the
witnesses and the synthesised blocks are later steps.

* Tool: `cmd/n42-corpus-select` (single read-only streaming pass, bounded memory).
* Output: `testdata/corpus/corpus.json` (schema `n42-differential-corpus-1`),
  `testdata/corpus/corpus.tsv`, `testdata/corpus/SHA256SUMS`.
* Re-run: `n42-corpus-select -datadir <source chaindata> -to 14609763 -out <dir>`;
  the output is deterministic (no timestamps, fixed order), so a re-run on the
  same source must reproduce `SHA256SUMS` except the `source` path field if the
  source lives elsewhere.

## Source

`/data/blockchain/mainnet-source-20261130/chaindata`, a gov5 MDBX opened with
`Readonly().Accede()`; nothing is written. It is chain ID 94 (the N42 native
chain). Facts the rules are built on, all read from the database:

* Canonical headers and bodies cover blocks 0..14,568,917. The requested range
  end 14,609,763 (the n7h replay range) is above the canonical head, so the
  tool clamps it: `corpus.json` records `requested_to`, `effective_to` (number
  and hash) and `source_canonical_head`. Every pick is in 1..effective_to.
* Every block carries two system transactions in the body (one first, one
  last); `txs` below counts user transactions only (stored tx amount minus 2).
* `Receipt` and `AccountChangeSet` stop at block 11,904,401. `StorageChangeSet`
  is pruned: it keeps rows for only 2,083 blocks (see `stats` in corpus.json).
  No state is read and nothing is re-executed.
* Stored chain config: every fork up to London/Arrow Glacier is active at block
  0; the only later fork is `beijingBlock` = 770000. There are no time-based
  forks (no Shanghai/Cancun/Prague).

## Selection rules (as implemented)

Candidates: canonical blocks 1..effective_to, pinned by number and hash.
Categories are filled in this order (the de-duplication order); a block taken
by an earlier category is skipped by every later one:

| # | category | quota | exact | rule |
|---|----------|-------|-------|------|
| 1 | `fork_boundary` | 2 | yes | first block of the first post-genesis fork (Beijing, 770000) and its successor 770001 |
| 2 | `empty` | 2 | yes | blocks with 0 user transactions, lowest numbers first |
| 3 | `gas_used` | 12 | yes | header `gasUsed` descending |
| 4 | `tx_count` | 8 | yes | user transactions descending |
| 5 | `block_bytes` | 8 | yes | length of the eth-form block RLP, descending |
| 6 | `distinct_senders` | 8 | yes | distinct senders over user txs, descending |
| 7 | `storage_writes` | 12 | no (proxy, v0) | see below |
| 8 | `contracts_touched` | 12 | no (proxy, v0) | see below |

Every ranking breaks ties toward the lowest block number, so the result does
not depend on scan order. Each ranked category keeps a bounded top-64 heap (the
most any category can lose to de-duplication is the 63 other picks). The
exact categories need no state: header, body and the stored transactions only.

Definitions
* user transactions: the stored tx amount minus 2; every block here carries one
  system transaction first and one last, which are not counted or exported.
* `block_bytes`: the length of the canonical Ethereum block RLP
  `[header, [tx...], uncles]` with an empty uncles list, each transaction in
  EIP-2718 form (a legacy tx is its RLP list inline, a typed tx is its envelope
  as an RLP string), and a fourth empty withdrawals list only when the header
  has a withdrawals root (none on this chain). It is the header encoded by the
  current N42 header codec; N42's verifiers, rewards and zkproof are not part
  of it.
* `distinct_senders`: distinct `From` of the user txs. The `TxSender` table of
  this source is empty, so the sender is the one stored with each decoded
  transaction (no signature recovery was needed; `txs_without_stored_sender`
  in `stats` must be 0).

### Fork boundary and the dropped system-call category

Forks come from the stored chain-config JSON (`*Block`/`*Time` keys; a time
fork maps to the first block with header time >= the value). Activation 0 is
"at genesis" and yields no boundary. Chain 94 has exactly one later fork,
Beijing at 770000, and no fork that adds block-start system calls (no
Cancun/Prague). A `system_call_only` category would be empty by definition,
so it is dropped; the two fork slots are the boundary block and its successor.

### Storage writes: proxy, v0 (`exact: false`)

The exact metric (distinct (address, slot) written per block) cannot be
derived from this source: the retained `StorageChangeSet` window covers only
2,083 blocks, and `Receipt` and `AccountChangeSet` stop at block 11,904,401.
The implemented ranking is distinct (address, slot) in the retained rows, then
`excess_gas` = `gasUsed - 21000 * txs` (floored at 0), then the lowest number.
This is NOT the chain's top-K by storage writes.

### Contracts touched: proxy, v0 (`exact: false`)

`targets` = distinct non-nil tx `to` addresses plus contract-creation txs, with
no code lookup (no state is read). It over-counts plain transfers. This is NOT
the chain's top-K by contracts touched.

`corpus.json` carries, per category, `exact` and (for proxies) a `limitation`
string.

### Stage 2 (later, separate branch)

Exact storage-write and contract-touch rankings come from the replay tool's
per-block hook during the next replay, which sees every write and every call
target. That is a later branch and does not copy the t-final output.

## Comparison point

The chain commits with deferred execution at depth 1: the state root after
executing block H is in `header(H+1).Root`, and the receipts root of H in
`header(H+1).ReceiptsRoot`. A corpus entry H is therefore checked against
`header(H+1).Root`, or against the post-state root of a snapshot bundle
(`post_state_root`, equal to `header(P+1).Root` for pivot P). Roots are
native-chain QMDB roots; a guest computing the legacy Keccak `IntermediateRoot`
cannot match them (see `docs/EVAL_TYPE1_ZKEVM.md`). No entry is the source
head.

## Status: v0 is a selection, not a runnable test

v0 fixes WHICH 64 blocks (numbers, hashes, and why each was chosen). It is not
yet a runnable differential test, and no client can run it today:

* re-executing historical block H needs the pre-state at H-1, which only a
  replay has; rs and n42-26 hold chain 94 only from the CP1 pivot (no
  historical bodies or state), and the chain-94 datadirs are frozen;
* the convenience export (below) is bound to the tsv hashes only by
  `SHA256SUMS`, not cryptographically, and lacks the system txs and the
  N42 body parts.

The runnable form is stage 2: during the next replay, a per-block hook writes a
self-contained case for each corpus block (format below), which every client
executes statelessly.

## Stage-2 case format (DRAFT `n42-diffcase-1`, for acks by rs and n42-26)

One directory per corpus block, `<H>/`, plus a top-level `SHA256SUMS`.
All byte values are 0x-hex; numbers are decimal JSON integers or 0x-hex
strings for 256-bit values.

* `case.json`, the context:
  `schema`, `chain_id`, the chain-config digest and the active fork flags at H,
  `deferred_depth` (1), `number`, `hash`, `parent_hash`, the replay tool sha
  that wrote the case, and the 256 ancestor hashes BLOCKHASH may read
  (`block_hashes: {number: hash}`, only those actually read).
* `block.json`, the full block AS EXECUTED, in execution order:
  the header fields by name (no codec dependency), `txs` as canonical
  EIP-2718 bytes, each with `index`, `sender` (as recovered by the replay)
  and `system: true|false` (the 2 system txs included in their real
  positions), and the N42 body parts (`verifiers`, `rewards`) as named
  fields.
* `prestate.json`, the READ SET at H-1: every account the execution touched,
  `{address: {nonce, balance, code_hash} | null}` (`null` = proven absent;
  absence changes gas and CREATE behaviour), `codes: {code_hash: code}`,
  and `storage: {address: {slot: value}}` for every slot read or written
  (value at H-1, zero included). A stateless executor MUST fail the case if
  it reads anything outside this set; that is a hook defect, not a client
  result.
* `expected.json`, the replay's results: per tx `{status, gas_used,
  cumulative_gas_used, logs}`, the block `gas_used`, `receipts_root`,
  `logs_bloom`, and the POST WRITE SET `{address: {nonce, balance,
  code_hash, storage: {slot: value}, destroyed}}` (only what changed). The
  native QMDB post-state root (`header(H+1).Root`) is included for reference
  only; stateless executors compare the write set, not the root.

A client passes a case when its receipts, gas, bloom and write set equal
`expected.json` byte for byte. Synthesised adversarial blocks use the same
format, with `prestate.json` taken from their fixed genesis.

## Convenience export (v0)

The v0 tool can also write `-export <dir>`
(this run: `/data/blockchain/gov5-work/corpus-out/blocks/`, not committed):
`<number>.rlp`, `<number+1>.header.rlp` and a `SHA256SUMS`. It is for
inspection only, for the reasons below.

### What the export contains, exactly

* `<n>.rlp`: `[header, [user txs in EIP-2718 form], uncles=[]]`, the header
  encoded by the N42 header RLP codec (all 24 field positions; absent optional
  fields omitted). Transactions are the user transactions; the 2 system
  transactions are not included. Verifiers, rewards, zkproof (N42-only block
  parts) are not included. Withdrawals: the chain has none.
* `<n+1>.header.rlp`: the same header encoding of block n+1.
* Not faithful, measured on this export (see `export` in `corpus.json`):
  the keccak of the exported header RLP does NOT equal the pinned block hash,
  and the Ethereum transactions root of the exported txs does NOT equal the
  header's `TxHash`, for every one of the 64 exported blocks. This source's block hashes and tx
  roots were produced under the older native header and tx-root conventions
  (headers carry a 65-byte seal in `Extra`, and the native transactions root
  is not the Ethereum MPT root), so the corpus hashes are pinned only by the
  tsv and the node RPC, not re-derivable from the exported bytes. The
  `header_rlp_hash_equals_pinned_hash` and `eth_tx_root_equals_header_tx_hash`
  counters report the exact numbers.

## Adversarial shape list

To be synthesised on a fixed genesis (not generated in this change). Each shape
is one block (or a short run) built to the gas limit, run through both
implementations, and compared at the comparison point above.

Storage
1. Write-heavy: SSTORE to fresh slots until the block gas limit.
2. Clear-heavy: SSTORE non-zero to zero over pre-populated slots (refund cap).
3. Transient-storage heavy: TSTORE/TLOAD loops, including across nested calls
   and a revert.

Calls
4. Call depth 1024 (and the failing 1025th call).
5. CALL / DELEGATECALL / STATICCALL mix, with value transfers and reverts.
6. CREATE and CREATE2 plus SELFDESTRUCT in one transaction (same-tx
   destruction and pre-existing-contract destruction).

Precompiles (worst-case inputs)
7. `modexp` at maximal operand sizes.
8. bn254 pairing with the maximal number of pairs.
9. BLS12-381 (EIP-2537): G1/G2 add and MSM, pairing, map-to-curve.
10. KZG point evaluation.
The post-quantum precompiles 0x14-0x17 are excluded: they are not enabled
(`PQPrecompilesTime` unset).

EIP-7702
11. Maximum authorizations in one transaction.
12. Delegation chains (A delegates to B which is itself delegated).
13. An authority that re-delegates and is then called in the same block.
14. A sponsored delegation (sender differs from authority).
15. A transaction calling a delegated account.
16. Re-delegation to the zero address (clears the code).

Size
17. Max-size block by calldata.
18. Log-heavy block (maximal LOG0..LOG4 with large data).
19. Access-list-heavy block (maximal addresses and keys).
20. One contract at the 24 KB code-size limit (deploy and call).

Refused types
21. A block whose candidate set includes a transaction of a type that Profile 1
    refuses (e.g. blob type 3). The block as built must not contain it; the
    vote check must refuse a block that does. There is deliberately no
    max-blob block (removed by ruling).

## Committed selection

`testdata/corpus/` holds the output of one run on the source (canonical head
14,568,917; `-to 14609763` clamped to it) with `-export`. Cost: 4 min 33 s wall
on a 4-core budget, peak RSS 17.7 GiB (almost entirely file-backed MDBX pages
of the 42 GB source; the selector's own heaps hold at most 64 blocks per
category). Reading the stored sender and the EIP-2718 encoding of every user tx
for the new metrics did not add a measurable cost over the first version of
this tool. The `stats` block of `corpus.json` records the scan counters (all
error counters are 0). The export is 128 block/header files plus `SHA256SUMS`,
4,896,760 bytes (5.1 MB on disk), measured on the 64 blocks: 0 of 64 exported
headers hash to the pinned block hash and 0 of 64 transaction sets reproduce
the header `TxHash` under the Ethereum MPT root.

Observed shape: the heaviest-gas blocks are 6190733/6190736 (1,428 transfers,
~30M gas) and the 2917xxx run (83 txs, ~28M excess gas, 832 retained
storage-slot changes each); that run also supplies all 12 `storage_writes`
proxy entries and most of `block_bytes` (large calldata). Blocks after
11,904,401 have no receipts or changesets, so only header- and body-derived
metrics exist for them.

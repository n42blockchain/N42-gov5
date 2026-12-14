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

## Stage-2 case format (DRAFT 2 `n42-diffcase-1`)

Draft 2 folds in the amendments of rs (review of cbbb4697) and n42-26
(`/data/n42-build/audit-notes/devnet/diffcase-1-n42-26-reply.md`, ACK with
A1-A7). Open for final acks.

### Ruleset: every case is a Profile-1 replay block

The corpus numbers are chain-94 source blocks, but a case is written by the
replay hook, so it is the block AS RE-EXECUTED by the Profile-1 replay: the
replay genesis config (every block and time fork at 0, `amsterdamTime` 0,
n42 profile), deferred depth 1, HotStuff-2. The legacy source rules (London +
`beijingBlock` 770000, or the built-in `params/chainspecs/mainnet.json`
schedule) never apply to a case, and no case has `deferred_depth` 0. The v0
`fork_boundary` category is therefore meaningless for stage 2 and is replaced
in v1 (two more `gas_used` blocks).

### Encoding

Every value is 0x-hex, u64 included; addresses lowercase; slots and storage
values 32-byte left-padded; map keys byte-sorted. Header fields use the EF
fixture names. One directory per case, `<H>/`, plus a top-level `SHA256SUMS`.

### Files

* `case.json`:
  `schema`, `chain_id`, the genesis `config` object (secret-free fields only:
  fork keys, chain id, blob schedule, the n42 profile/consensus parameters; the
  AM39 config digest alongside), `deferred_depth` (1), `number`, `hash`,
  `parent_hash`, the writer's git sha, and `block_hashes` = every
  BLOCKHASH / EIP-2935 lookup the execution made (`{number: hash}`).
* `block.json`, what the executor consumes:
  * `header`: every field by name, including those execution reads:
    `coinbase` (fee recipient), `number`, `timestamp`, `gasLimit`,
    `baseFeePerGas` (as written: EIP-1559 over the PARENT header's carried
    gasUsed, i.e. H-2's execution; never recompute it from H-1), `mixHash`
    (0), `parentHash`, `parentBeaconBlockRoot` (the committee-evidence root on
    P1), `slotNumber`, `excessBlobGas` (0), and the full `extraData`;
  * `carried`: header(H)'s deferred fields, which are H-1's results:
    `{stateRoot, receiptsRoot, logsBloom, gasUsed, requestsHash}`, for
    reference only;
  * `txs`: the user transactions only, as canonical EIP-2718 bytes with
    `index`, `type` and `sender` (as recovered by the replay; executors
    re-recover and compare). There are NO system txs: the 2 per-block slots
    in the gov5 store are empty tx-number slots, not transactions;
  * `post_tx_credits`: the native end-of-block balance credits in application
    order, `[{address, wei, source: reward|dev|faucet|hardfork_alloc}]`,
    applied after the last tx (rs and n42-26 apply them as withdrawals / plain
    increments; absent accounts are created). Every amount is > 0:
    gov5 credits only positive rewards, so EIP-161 never sees a zero
    increment;
  * `verifiers`, `rewards`: the N42 body parts verbatim, for reference.
* `prestate.json`, the READ SET at H-1: every account, code and storage read
  the execution made, system calls included:
  `accounts: {address: {nonce, balance, code_hash} | null}` (`null` = absent;
  an existing empty account is NOT null), `codes: {code_hash: code}`,
  `storage: {address: {slot: value}}` (zero = absent; every slot read or
  written appears). This includes the four system contracts (EIP-4788,
  EIP-2935, EIP-7002, EIP-7251) with their code and the slots they touch.
  An executor that reads outside the set REPORTS the key (address/slot) and
  stops that case; the report is triaged as a hook gap (the hook widens) or a
  client difference. It is not an automatic client failure.
* `expected.json`, block H's OWN results (what header(H+1) carries):
  * per tx: `type`, `status`, `gas_used`, `cumulative_gas_used`,
    `regular_gas`, `state_gas` (EIP-8037), `logs` (EIP-7708 transfer logs
    included, inline in execution order), and the receipt bytes in the P1
    flat form;
  * block: `gas_used` (= max(regular, state) under EIP-8037),
    `regular_gas_used`, `state_gas_used`, `receipts_root` (the Profile-1 flat
    keccak over the receipts, NOT the Ethereum MPT root), `logs_bloom`,
    `requests` (EIP-7685 bytes) and `requests_hash`;
  * `writes`, the POST WRITE SET: `{address: {nonce, balance, code_hash,
    storage: {slot: value}, destroyed}}`. A key appears only if its post value
    differs from its pre value; an account with any storage change carries its
    full account entry; a slot changed and restored within the block is
    absent; the system caller 0xff..fe has no entry; storage value 0 =
    deleted; `destroyed: true` = full storage wipe before the listed values
    (compare the flag and the later writes; a read-set executor cannot list
    the wiped slots);
  * `state_root_qmdb`: header(H+1).Root, informational only.

### System-call order on Profile 1

Before the txs, every client: EIP-4788, then EIP-2935 (gov5
`internal/blockhelp.go:271-274`). No EIP-8282. Both EIP-8282 predeploy addresses are listed as
`null` in `prestate.json`. A client may read them while skipping the
8282 calls (rs does), and a strict DB must not report those reads.

After the txs the clients differ in order, and the difference is harmless:

* gov5: EIP-7002, then EIP-7251, then the credits.
  `ProcessExecutionBlockEnd` (`internal/state_processor.go:337`,
  `internal/parallel_processor.go:699`, miner `internal/miner/worker.go:2036`,
  replay `internal/replay/engine_v2_profile1.go`) runs before
  `engine.Finalize` (`state_processor.go:362`, `parallel_processor.go:706`).
  `HotStuff.Finalize` credits the reward function's payouts, then
  `devBlockReward` to the coinbase, then the dev faucet.
* n42-26: the credits (as withdrawals), then EIP-7002, then EIP-7251.

The two orders commute. The 7002/7251 system calls read and write only their
own contracts' storage. They do not read balances, and the system caller pays
no gas. The credits touch only balances. So the read set, the write set and
`requests` are the same in both orders.

`post_tx_credits` lists the credits in gov5's application order. A case writer
must not reorder them. The case's read and write sets include the system
calls' accesses, whether a client runs them as EVM calls or writes the slots
natively.

### Pass rule

A client passes a case when its per-tx results, block gas fields, receipts
root, bloom, requests hash and write set equal `expected.json` byte for byte.
Roots are not compared (the QMDB root needs the whole forest at H-1).
Synthesised adversarial blocks use the same format, with `prestate.json`
taken from their fixed genesis.

### Harness notes

rs: an error-on-miss `Database` over `N42EvmConfig` comes with stage 2.
n42-26: `N42EvmConfig::executor(db)` with a read-set `ReplayDb`
(qmdb_replay_main.rs:182-227) is the hook point; run the serial executor.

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
  tsv, not re-derivable from the exported bytes. The
  `header_rlp_hash_equals_pinned_hash` and `eth_tx_root_equals_header_tx_hash`
  counters report the exact numbers.

## Required vectors: ecrecover across account code states (requirement, 2026-12-13)

Owner: gov5. This file and `testdata/corpus/` (generated by `cmd/n42-corpus-select`) are the only committed cross-client
corpus; n42-rs and n42-26 (checked at origin/main) hold no corpus of their own and only consume. "mx7702" was a mixed
three-client round (evidence: `/data/n42-build/mx7702/`), not a corpus. The vectors below exist as `testdata/corpus/ecrecover-state/vectors.json` (direct precompile calls)
and, for the account-code call paths, `testdata/corpus/ecrecover-state/block-fixture.json` (one Profile-1 block).

Matrix: account code state x ecrecover input. All three clients (gov5, n42-rs, n42-26) must return byte-identical results.

* Code state: (a) empty code; (b) EIP-7702 delegation marker `0xef0100 || addr` (23 bytes); (c) ordinary contract code.
* Input classes (each a named cell, see `input_kind` in the vectors):
  * valid signature (recovers the signer, 32 bytes left-padded);
  * high s (s replaced by N-s, v flipped): still recovers, the precompile has no low-s rule;
  * empty output, no error: s >= N (`s_ge_n`, `s_eq_n`), r >= N (`r_eq_n`), r = 0 (`r_zero`), s = 0 (`s_zero`),
    nonzero high bytes in the 32-byte v word (`v_word_high_byte`), v other than 27/28 (`bad_v`, `v_raw_0`, `v_raw_1`),
    r not on the curve (`r_not_on_curve`: no point has x = r);
  * a flipped byte of r, s or the hash is NOT an invalid signature: it recovers another, non-empty address
    (`flip_r_byte`, `flip_s_byte`, `flip_hash_byte`);
  * input length: shorter than 128 bytes is zero-padded on the right (`short_input_97`), longer is truncated to the
    first 128 (`long_input_160`), empty input gives empty output (`empty_input`); gas is 3000 for every length.
* Replay: the same valid input used again, in the same block or a later one, is byte-identical to the valid cell
  and so is not a separate vector; the block fixture below runs the same input in several transactions.

Expected semantics: the ecrecover precompile (0x01) is state-independent. For a given input it returns the same recovered
address (32 bytes, left-padded) for valid and replayed signatures, and empty output for the invalid classes above,
regardless of the code of any account, including the recovered signer. A delegated account must not be special-cased: no
client may refuse, alter or re-route the call because the signer or the caller carries a delegation marker. Gas is the
fixed 3000 for every input. Calling an account whose code is the delegation designator `0xef0100 || 0x01` runs the
(empty) code of 0x01 and does NOT run the precompile.

Layout: `testdata/corpus/ecrecover-state/vectors.json` (schema `n42-ecrecover-state-2`: input class, call input hex,
expected output hex, gas) plus an entry in `testdata/corpus/SHA256SUMS`. A cell is a direct call to 0x01. The account
code states are exercised by the block fixture (genesis, signed transactions, expected state root and receipts).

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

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

Candidates: canonical blocks 1..effective_to, one entry per block number, pinned
by number and hash. Categories are filled in this order, and a block taken by an
earlier category is skipped by every later one (so the quotas always add up to
64 when enough candidates exist):

| # | category | quota | rule |
|---|----------|-------|------|
| 1 | `gas_used` | 16 | header `gasUsed` descending |
| 2 | `storage_writes` | 12 | see "storage writes" below |
| 3 | `contracts_touched` | 12 | see "contracts touched" below |
| 4 | `tx_count` | 8 | user transactions descending |
| 5 | `empty` | 4 | blocks with 0 user transactions, lowest numbers first |
| 6 | `system_call_only` | 4 | see below |
| 7 | `fork_boundary` | 8 | see below |

Every ranking breaks ties toward the lowest block number, so the result does not
depend on scan order. Each ranked category keeps a bounded top-64 heap (the
most any category can lose to de-duplication is the 63 earlier picks).

### Storage writes (proxy, not exact)

The exact metric is the count of distinct (address, slot) written in a block.
This source cannot give it: the per-block storage changesets are pruned (rows
for 2,083 blocks only) and re-execution is out of scope. The implemented
ranking is, lexicographically:

1. `sto_slots`: distinct (address, slot) among the retained `StorageChangeSet`
   rows of the block (exact where rows were retained, 0 elsewhere);
2. `excess_gas` = `gasUsed - 21000 * txs`, floored at 0 (execution gas above
   the plain-transfer base: a proxy for work done in contracts, including
   storage writes);
3. lowest block number.

Both values are recorded per entry. The entries of this category are therefore
"heaviest retained storage-write blocks, filled by the excess-gas proxy"; they
are not guaranteed to be the true top 12 by storage writes.

### Contracts touched (proxy)

The source has no code lookup and, past block 11.9M, no receipts, so "has code"
and "log-emitting addresses" cannot be applied uniformly. Implemented:
`targets` = number of distinct non-nil transaction `to` addresses plus the
number of contract-creation transactions (`to` nil). It over-counts plain
transfers to externally owned accounts; it is an upper bound on contracts
called.

### System-call-only blocks

The rule is: the first block with no user transactions at or after each fork
that adds block-start system calls (Cancun EIP-4788, Prague EIP-2935; config
keys `cancunBlock/cancunTime/shardingForkTime/pragueTime/pectraTime`). This
chain has no such fork, so there are zero such blocks and the 4 slots are
filled with the next empty blocks after the 4 of category 5 (the rank order of
the empty category continues). The entries are labelled in `note`. Since every
block here carries system transactions, an "empty" block is in practice a
system-transaction-only block.

### Fork boundaries

Forks are read from the stored chain-config JSON (`*Block` and `*Time` keys;
time forks are mapped to the first block with header time >= the value).
Activation 0 is "at genesis" and yields no boundary. For each distinct
activation block A > 0 the window A, A-1, A+1, A-2, A+2, ... is generated
(interleaved across forks, nearest first), and the first 8 blocks not yet taken
are chosen. This chain has one post-genesis fork (Beijing at 770000), so the 8
entries are 770000 (first block of the fork), 769999 (last block before it) and
the six nearest neighbours; `note` carries the offset.

## Comparison point

The chain commits with deferred execution at depth 1: the state root after
executing block H is in `header(H+1).Root`. A corpus entry H is therefore
checked against `header(H+1).Root`, or against the post-state root of a
snapshot bundle (`bundle.json` `post_state_root`, which equals `header(P+1).Root`
for pivot P). Block `effective_to` has no checkable successor in the source if
it is the canonical head; no entry is the head here, the last selected block
must satisfy H < source head. Roots are native-chain QMDB roots; a guest that
computes the legacy Keccak `IntermediateRoot` cannot match them (see
`docs/EVAL_TYPE1_ZKEVM.md`).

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

`testdata/corpus/` holds the output of one run on the source
(canonical head 14,568,917; `-to 14609763` clamped to it). Run cost: 8 min 5 s
wall on a 4-core budget; peak RSS 13.7 GB, almost entirely file-backed MDBX
pages of the 42 GB source (the selector's own heaps hold at most 64 blocks per
category). The `stats` block of `corpus.json` records scan counters.

Observed shape of the selection: the heaviest-gas blocks are 6190733/6190736
(1,428 plain transfers each, ~30M gas) and the 2917xxx run (83 txs, ~28M
excess gas, 832 retained storage-slot changes each); the 12 `storage_writes`
entries all come from the same 2917xxx run, which is the only heavy
storage-writer left in the retained changesets. Blocks after 11,904,401 have
no receipts or changesets, so their only metrics are header and body based.

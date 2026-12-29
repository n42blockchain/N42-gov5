# Replay v2 into a profile-1 chain

`n42 replay-v2 --p1-genesis` replays the old N42 main chain (chain 94) into a
new chain that follows the mixed production standard, profile 1, from block 1.
Every replayed block is a profile-1 block. A live profile-1 validator set can
continue the chain from its head.

## What each block carries

- **Header** (`internal/replay/profile1.go`, `P1Sealer`):
  - view = number; coinbase = leader of the view.
  - Timestamp on the genesis 8 s slot grid: the slot a leader would stamp at the source block's time, never before the parent's slot + 1.
  - gasLimit = `hotstuff.gasLimit`; EIP-1559 base fee from the parent header.
  - Deferred fields carry the parent's executed result (depth 1, `requestsHash` included).
  - Zero constants and blob fields; element 22 absent; `slotNumber` = number; registry root always present.
- **extraData**: the parent's CommitQC, signed by every genesis validator in the H2-v4 commit domain, plus the leader's BLS seal.
- **Committee evidence**: 512 of the `committeePool` (200,000 keys, ramp 1M), byte-identical to what the live committee pool builds. The next header's `parentBeaconRoot` links it.
- **Execution** is that of the live `StateProcessor`: EIP-4788, EIP-2935, the transactions, EIP-7002/7251 requests, then `Finalize` (dev block reward).

## Owner decisions (2026-11-26)

- **D1. One rule set for all history; the repair is by balances only, delivered by prelude transfers from one funder** (revised 2026-11-28).
  - Every block executes under profile-1 / Amsterdam rules from block 0. No per-block exception to the source rules exists, no contract is predeployed, and no transaction is re-signed (historic gas limits stay). `--p1-source-tx-rules` stays a diagnostic only.
  - Root cause of the failures before the repair: a 21,000-gas transfer into a fresh account cannot pay the EIP-8037 new-account state gas (183,600). It halts with status 0 and moves no value. The recipient then cannot pay its own transactions (dropped, insufficient funds), and every later transaction of that sender is dropped on its nonce.
  - The repair credits two kinds of balance before history starts:
    - **precreate**: one wei to each fresh recipient of such a transfer. A non-empty account (EIP-161) is charged no new-account state gas.
    - **topup**: the exact shortfall (`want - have`) to each sender that still cannot pay gas * price + value.
  - The genesis stays lean (owner decision 2026-11-28, second part): it keeps only balance-only accounts of about >= 100 N (1 N = 1e18 wei). Every smaller balance-only account moves to prelude transfers, and zero-balance balance-only accounts are deleted. Accounts with code, storage or a nonce (the system contracts 0x...7002, 0x...7251, 0x...2935, 0x...Beac02 among them) always stay unchanged, whatever their balance. It gets ONE extra account, the prelude funder (secret key `prelude-funder.key` in the secrets directory), holding the summed credits plus a gas budget. **Prelude blocks** right after the genesis, before the first replayed source block, carry ordinary signed transfers from the funder that credit every delta address with exactly its summed delta. The resulting balances equal those a genesis-alloc credit would give.
  - What the repair cannot fix stays failed:
    - Transactions whose gas limit cannot cover the new storage, contract or access gas are included with status 0. The nonce advances, so no cascade follows.
    - Transactions the protocol refuses (intrinsic gas or calldata floor above the gas limit) are dropped and counted. The protocol cannot include them as failed.

### Repair procedure

1. `replay-v2 --p1-repair-out delta.json` replays on the current genesis. When a transaction would fail for a fixable reason, the pass injects the credit into the state right before it, records it (address, wei, kinds, first block) and continues.
   - The delta is written after every committed batch, and a resumed pass continues it.
   - The delta is public chain-derived data.
2. `replay-p1-genesis ... --prelude-delta delta.json --prelude-funder-key <secrets>/prelude-funder.key` adds the funder to the genesis alloc with balance = sum of the deltas + n * gasPerTx * maxFee * 1.1. `--prelude-delta` is repeatable, and the deltas add up. Without these flags the genesis is unchanged. Lean genesis: add `--prelude-threshold 100 --prelude-moved-out moved.json` (decimal N; needs the funder key). After the alloc is built, each balance-only account (no code, no storage, nonce 0) with 0 < balance < threshold leaves the alloc and is written to `moved.json` in the delta format (wei, first block 0, no precreate, 0 topups); zero-balance ones are deleted and only counted in the output. The funder budget covers the moved file exactly like the `--prelude-delta` files. Pass `moved.json` to replay-v2 as one more `--p1-prelude` file: the transfers of all files are summed per address (an address in several files gets one transfer with the total) and sorted by address, so file order does not matter, and genesis and replay compute the same funder budget from the same summed list. Without the new flags the genesis is byte-identical (golden-hash test). (`--extra-alloc` still writes the credits into the alloc directly; `--new-prelude-funder-key <file>` generates a funder key, mode 0600, and prints only its address.)
3. `replay-v2 ... --p1-prelude delta.json --p1-prelude-funder-key <secrets>/prelude-funder.key` (same files as step 2) writes the prelude on a fresh target, then replays the source from block 1:
   - one transfer per delta address, sorted by address, nonces 0..n-1, type 2, chain id of the target, one-wei tip (a zero tip deletes the empty coinbase after every transfer, EIP-161, and each deletion drops the replay read cache), fee cap twice the genesis base fee, gas limit 21,000 + 183,600 (`P1PreludeGasPerTx`);
   - packed up to the gas target (gasLimit / 2 by summed gas limits, 73 transfers per 30M block), so the derived base fee never rises during the prelude;
   - sealed like every replayed block (P1Sealer: header, CommitQC, committee evidence; each one slot after its parent). The source blocks keep the slot rule, so the first ones may shift by a few slots;
   - every transfer must succeed, or the run stops;
   - the target records the prelude (block and transfer count, digest of funder, gas and transfer list). A resumed run does not re-emit it and refuses other prelude flags. The stats `p1Diag` holds `prelude_blocks` and `prelude_txs`; prelude transfers are not counted as source transactions.
4. A clean replay with the prelude reproduces the repaired outcomes. A transaction whose logic reads a balance earlier can still diverge: a second repair pass on top (step 1 with the prelude flags) records what is left, and the iteration stops when a pass records nothing new. `replay-v2-p1-audit` audits prelude blocks like any other block.

Trial, blocks 1..1,400,000 (191,911 transactions), 2026-11-28:

| run | ok | status 0 | dropped |
|---|---|---|---|
| original genesis | 400 | 2,950 (2,949 new-account halts) | 188,561 (12,880 root, 175,681 nonce cascade) |
| repair pass 1 | 191,888 | 23 | 0 |
| clean replay, genesis alloc + delta 1 | 191,888 | 23 | 0 |
| repair pass 2 on that genesis | 191,888 (empty delta) | 23 | 0 |
| clean replay, funder genesis + prelude | 191,888 | 23 | 0 |
| repair pass 2 on the prelude | 191,888 (empty delta) | 23 | 0 |

- Delta 1 has 13,478 addresses: 13,344 precreated, and 135 topped up with 2,393.75 ETH in total.
- The prelude for delta 1 is 185 blocks with 13,478 transfers (73 per block); the target head moves from 1,400,592 to 1,400,777, and the outcome counters equal the genesis-alloc variant exactly. The funder genesis is 283,920 bytes against 1,355,721 for the genesis-alloc variant (2,841 alloc accounts instead of 16,228).
- A resumed run neither re-emits the prelude nor accepts a run without the prelude flags.
- The 23 residual status-0 transactions ran out of gas under the new gas schedule. The source had them succeed.
- `replay-v2-p1-audit` passed on the genesis-alloc target (blocks 1-1,400,592) and on the prelude target (blocks 1-1,400,777, 205,389 transactions = 191,911 + 13,478 prelude transfers). On the prelude target the maximum slot gap is 680,424 s: the jump from the genesis time to source block 1's time, which on the genesis-alloc target falls between the genesis and block 1, now falls after the last prelude block.

The stats JSON key `p1Diag` holds the outcome diagnostics:

- `tx_ok`, `tx_status0`, `tx_dropped`;
- status against the source receipt: `status_match`, `status_src_ok_now_failed`, `status_src_failed_now_ok`, `dropped_src_ok`;
- `root_drop_<class>` (the first drop of a sender) and `cascade_drop_<class>` (later drops, out of nonce step);
- `status0_newaccount_state_gas` and the drops of its recipients, `root_drop_*_after_newaccount_halt`;
- `repair_precreate`, `repair_topup`, `repair_topup_unresolved`.

- **D2. Base-fee price changes are accepted.** The base fee re-derived from the parent header decays to 7 wei. No transaction falls below it, and about 1.5k dynamic-fee transactions pay a different effective price.
- **D3. Historic rewards become a genesis pre-fund.** The source chain's body rewards (historic APoS rewards: 666 blocks, 2,274 entries, 104 addresses, about 1,372.7 ETH) cannot be credited per block without a history-specific rule.
  - `replay-p1-genesis --source` sums them per address into the genesis alloc instead.
  - `--prefund-out` writes the per-address table. The table is public chain data.
- **D4/D5. Secret keys.** The validator BLS keys and the committee-pool seed are secret and local only. The genesis embeds the seed (`committeePool.seedHex`), so a genesis built with it is secret too.
  - `replay-p1-genesis --pool-seed-file --validator-secrets-file` reads them from files, never prints them, and writes the genesis mode 0600.
  - The prelude funder key (`prelude-funder.key`, 64 hex, mode 0600) is secret the same way. Its address is public; the genesis holds only the address.
  - Never commit, log or copy them into shared directories. A replay target built from them is not to be shared either.

## A throwaway chain of the real size

`replay-p1-genesis --chain-id <id>` makes a genesis with another chain id, for
tests that need the real state size but not the live keys. It needs its own
pool seed, validator and funder key files, and refuses files from the
`.n42-secrets` directory; chain 94 in turn takes key files from there only. The
check goes by path: it does not recognise a copy of a live key elsewhere.
The replay takes the id from the genesis. Source transactions keep their
chain-94 signatures and execute with the stored sender, so the result starts
from a datadir or a bundle but cannot be re-imported block by block. Nearly
all accounts come from the prelude: a run with a small `--to` already has the
full account set.

## Receipt comparison against the source (2026-12-03)

The replay counter `ReceiptMatch` / `ReceiptMismatch` compares the replayed
receipts root with the source header's `ReceiptHash`. It is an observation,
not a gate: profile 1 runs every source transaction under its own rules from
genesis, so most blocks with transactions differ by design. EIP-7708 adds a
transfer log, and EIP-8037/8038 reprice gas.

`cmd/replay-receipt-diff` (read-only on both databases) separates the
expected differences from changed outcomes. Per transaction it compares the
status and the logs after removing the EIP-7708 system logs. It reports gas
differences separately. Where the source stored no receipts, it hashes the
target receipts without the EIP-7708 logs and compares the result with the
source `ReceiptHash`. `cmd/rcpt-reexec` re-runs one source transaction under
the source rules and under the profile-1 rules, to explain a single
difference.

Full run on the v1.3 target `t-fix` (the valid chain; source blocks
1..14,568,917, target head 14,700,561, zero mapping errors):

| measure | count |
|---|---|
| blocks with transactions compared | 12,585,951 |
| transactions compared per receipt | 21,892,814 |
| of which carry EIP-7708 system logs (expected) | 21,884,721 |
| status ok -> fail | 1,292 |
| status fail -> ok | 22 |
| log differences after removing EIP-7708 logs | 13,089 |
| gas / cumulative gas differences (expected) | 29,394 |
| contracts with code on the source head but none on the target head | 60 |
| of which the creation succeeded on the source and failed on the target | 59 |
| transactions sent to a missing contract | 15,144 |
| blocks without source receipts (block hash check only) | 2,613,126 |
| of which match by hash after removing EIP-7708 logs | 2,385,475 |
| of which differ | 227,651 |

- One identified cause of changed outcomes is the gas repricing: a contract
  creation that succeeded on the source runs out of gas under the new rules,
  the contract is missing on the target, and later calls to it change their
  status or logs. This run does not attribute every ok -> fail, fail -> ok or
  log difference to a cause.
- One of the 60 missing contracts is not tied to a failed top-level creation.
- The 227,651 hash-only differences cannot be broken down per transaction,
  because the source has no receipts for those blocks.
- ACCEPTED on 2026-12-03 by the multi-client coordinator, on the owner's
  delegation, on the cause breakdown below. These differences are the
  intended outcome of the profile-1 rules, not replay defects.

### Cause breakdown (2026-12-03)

All 1,314 status flips were re-executed with tracing; the re-execution
reproduces each stored replay receipt in status and gas. Unexplained: 0.

| Class | Cause | Count |
|---|---|---|
| ok -> fail, rule | EIP-8037 code-deposit state gas (1,530 gas/byte), top-level creation | 52 |
| ok -> fail, rule | EIP-8037 code-deposit state gas, inner CREATE (constructor reverts) | 1 |
| ok -> fail, rule | EIP-8037 new-slot state gas, out of gas at SSTORE (36 token calls, 1 creation) | 37 |
| ok -> fail, cascade | ERC20InsufficientBalance on one token after earlier 8037 failures | 647 |
| ok -> fail, cascade | ERC20InsufficientAllowance on two tokens after earlier 8037 failures | 548 |
| ok -> fail, cascade | out of gas at SSTORE on a slot left empty by an earlier failure | 2 |
| ok -> fail, cascade | creation needs a contract missing after a failed creation | 5 |
| fail -> ok, cascade | call into empty code left by a failed creation (the source reverted) | 22 |
| unexplained | | 0 |

- Direct rule effects: 90. Cascades: 1,224 (1,202 ok -> fail, 22 fail -> ok).
  The calldata floor, EIP-7702, precompile changes and the code-size limit
  cause none of the flips.
- Missing contracts (60): 59 are failed creations (54 by rule: 52 top-level
  code deposit, 1 inner CREATE, 1 SSTORE; 5 by cascade). The 60th was
  deployed on the source by a factory whose own creation failed on the
  replay (its constructor's inner CREATE hit the code-deposit gas), so the
  deploying transaction is a plain call to empty code on the replay.
- Transactions sent to missing addresses (15,144): 59 are those creations;
  the other 15,085 succeed on the replay as plain calls to empty code with no
  logs, and none of them is in the ok -> fail class.
- 11 of the 22 fail -> ok transactions declare gas limits of about 29M, above
  2^24. They are includable: profile 1 caps max(intrinsic, floor) at 2^24 at
  inclusion and regular gas in execution, not the declared gas limit
  (coordinator ruling, 2026-12-03).
- State at the head: plain state and QMDB agree (6,733,137 accounts, 24,587
  storage slots, 6,757,724 live keys; 0 plain-only, differing or QMDB-only),
  and the CP1 bundle imports to the same state root in gov5 and n42-rs.

Limits of this acceptance, stated plainly:

- Source receipts end near source block 11.9M. Above that only block
  receipt-hash checks are possible: 227,651 block receipt hashes differ and
  are not classified per transaction.
- The token cascades are inferred from the revert codes and from each
  token's first divergence (itself an EIP-8037 failure); they are not traced
  one by one back to a root transaction.

## Extension past the source head (reserve mode, 2026-12-04)

Without reserve mode, moving the source head or finding a new credit changes
the genesis or the prelude and forces a full replay from block 1. Reserve
mode appends instead.

- **Genesis.** `replay-p1-genesis ... --source <src> --source-to H
  --prelude-funder-key <secrets>/prelude-funder.key --funder-reserve <wei>
  --reward-delta-out rewards-1-H.json` gives the funder ONE fixed balance
  (refused if below the prelude's need) and keeps the source rewards out of
  the alloc. They go to the reward delta, which carries `sourceTo` = H.
  Without `--funder-reserve` the tool behaves as before.
- **First run.** `replay-v2 ... --p1-prelude rewards-1-H.json [--p1-prelude
  delta.json ...] --p1-prelude-funder-key ... --to H`. The prelude pays the
  rewards and the credits, and the target records H as its funded source
  head (`replay_p1_funded_to`). A first run with `--to` past H is refused.
  Any later run past the funded head is refused without `--p1-extend`.
- **Extension to H'.** Every extension run passes the same `--p1-prelude`
  files and funder key as the first run, plus `--p1-extend --to H'`. It
  adds signed funder transfers (prelude format, nonces continue from the
  funder's nonce, fee cap twice the base fee after H) that pay (i) the
  source body rewards of H+1..H' summed per address and (ii) the
  `--p1-extend-credits` files. The source transactions of H+1..H' replay
  unchanged. The validator set and rules do not change.
- **Where the transfers go.** At the start of the replayed source blocks,
  before the source transactions, as early as there is room and no later
  than the source block that first needs the credit (`sourceBlock` in the
  credit file; an entry without it is due at H+1). A reward is due at the
  source block that first pays it. The gas limits of a block's source
  transactions plus its transfers stay within the gas target, so every
  source transaction still fits and the transfers never raise the base fee
  above the previous block's. Source transactions of earlier blocks can
  raise it: a block whose base fee might exceed the transfers' fee cap (an
  upper bound from the gas limits of the blocks before it) takes no
  transfer. A separate block would take a slot, and every extension would
  move the head further ahead of the source clock. Only transfers that do
  not fit in time go to extension blocks right after the replayed block of
  H.
- **Checks before anything is written:** the target genesis must be the
  `--p1-genesis`, which also fixes the validator set. The checkpoint must
  be the funded head. The funder balance must cover every transfer value
  plus n * gas * fee cap * 1.1. A shortfall stops the run with "nothing
  written". `--from` must not skip source blocks.
- **Checks during the run:** every funder transfer must apply and succeed,
  as in the prelude. One that fails stops the run, and earlier batches are
  already in the target then. The probe finds such a transfer first: it
  runs the same blocks on a copy and writes its result only when it
  completes. An extension is complete only when the funder's nonce shows
  that every transfer was paid.
- **Record.** The target stores the extension (`replay_p1_ext_last`, a
  manifest with `complete: false`) and moves the funded head to H' in the
  first batch of the run. That batch is one MDBX transaction: the
  extension blocks, the record, the funded head, the first source blocks,
  the QMDB entry log and twig data, the history indices and
  `replay_src_height` commit together or not at all. A crash before the
  commit leaves the target at H with no record, and the rerun plans the
  extension again.
- **Resume.** An interrupted extension run resumes with the same command
  (`--p1-extend-probe` is optional on a resume). Credits other than the
  recorded ones are refused. A run without `--p1-extend` resumes and
  completes an append too, once no funder transfer is left to pay. The
  record has format 3. An extension that a tool began in format 2, with all
  transfers in extension blocks, resumes as it was planned. One whose
  transfers would now be placed otherwise is refused, and must be finished
  with the tool that began it. Tools that write
  format 2 refuse a format 3 record: they would leave its inline transfers
  unpaid.
  In short: an extension begun with one tool is finished with a tool that
  knows its format.
- **Only an unused output.** An output that a member has already started on is
  neither extended nor replayed again. The one chain 94 uses is such an output.
- **Completion.** When H' is replayed, the run marks the record complete,
  in one transaction with the head after the extension (number, hash,
  executed state root). Then it writes `p1-extension-<H+1>-<H'>.json` and
  adds the same manifest to the cumulative `p1-extensions.json`. A rerun
  (same command, or without `--p1-extend`) that finds the range replayed
  but the record not complete completes it. A rerun that finds it complete
  writes missing manifest files and checks present ones. A file that
  differs from the record fails the run. A new extension first completes
  the previous one. A run never reports success with H' replayed and no
  consistent manifest.
- **Manifest** (format 3): H, H', source hashes of H and H', genesis
  hash, rules, tool version and commit (params version, VCS revision),
  mode (`append`), credit-set digest, transfer digest, the replay height,
  hash and state root of the head before and after, the extension block
  numbers (`extensionBlocks`, usually empty), the source blocks that start
  with funder transfers and how many (`inlineBlocks`), the transfer,
  credit and reward counts and totals, the funder nonce and balance before and after, the probe's expected head
  (`expectedHeadNumber`, `expectedHeadHash`), `postAppendNewCredits` and
  `complete`. With it, the source-to-replay height offset can always be
  recovered.
- **Rules.** The first run of a reserve-mode target records its rules in
  `replay_p1_rules`. A target built before this record gets it from its
  first extension. The rules are `--p1-source-tx-rules` (with a digest of
  that config), a digest of the target chain config, `--p1-source-rewards`
  and the gap settings. Every later run on the target must use the same
  rules. Each record holds them too. A new extension and a resumed one
  check the record's rules and genesis hash, the source hashes of H and
  H' (another source chain is refused), and the target hash of the head
  the extension followed. A new extension also checks that the target
  head is the previous extension's recorded head after.
- **Probe binding.** An append must match a probe:
  - A probe is `--p1-extend --p1-repair-out <credits> --p1-probe-out
    <probe.json>` on a copy of the target. When its range is replayed, it
    writes the probe result. Probe copies cannot be resumed as targets or
    extended.
  - An append is `--p1-extend --p1-extend-probe <probe.json>` (no
    `--p1-repair-out`). The append refuses these probes, before anything
    is written:
    - a probe that found new credits;
    - a probe with another credit set (`--p1-extend-credits`) or other
      transfers (funder, nonce, fee cap, amounts, placement);
    - a probe with another range, source, genesis, rules or head before.
  - While the append runs, it counts what a repair pass would credit in
    the range (the post-append probe). It does not change any state, and
    each batch persists the count (`replay_p1_ext_check`).
  - The extension is complete only when that count is 0 and the append
    reached the probe's head number and hash. Otherwise the record stays
    incomplete, no manifest is written, and every rerun fails. Restore the
    target from its pre-append copy.
- **Per-range data.** The stats file of an extension run is named by its
  range: `--output stats.json` writes `stats.<H+1>-<H'>.json`. Name the
  credit and probe files by range as well.

Probe result (`--p1-probe-out`, JSON, format 1): `version`, `from` (H), `to`
(H'), `sourceFromHash`, `sourceHeadHash`, `genesisHash`, `rules`,
`headHashBefore`, `creditsDigest` (Keccak over the credits summed per
address and sorted: address, 32-byte wei, precreate byte),
`extensionDigest`, `newCreditAddresses`, `newCreditWei`, `headNumber`,
`headHash`, `stateRoot`, `toolVersion`, `toolCommit`.

### Operator steps

1. Probe 1, on a copy:
   `cp -a --reflink=always <target> <probe1>`, then
   `replay-v2 ... --target <probe1> --p1-extend --to H' --p1-repair-out credits-<H+1>-<H'>.json --p1-probe-out probe-<H+1>-<H'>.json`.
   The run resumes from the copy's checkpoint, and its extension pays the
   rewards only. The repair pass records the credits of H+1..H' in a new
   delta.
2. Probe 2, on a second copy, with those credits:
   `cp -a --reflink=always <target> <probe2>`, then
   `replay-v2 ... --target <probe2> --p1-extend --to H' --p1-extend-credits credits-<H+1>-<H'>.json --p1-repair-out credits-<H+1>-<H'>-check.json --p1-probe-out probe-<H+1>-<H'>-check.json`.
   The result must show `newCreditAddresses: 0`. Otherwise, pass both
   credit files and repeat this step on a fresh copy.
3. Append. Keep a reflink copy of the target first. Then run the same
   command on `<target>` without `--p1-repair-out` and `--p1-probe-out`,
   plus `--p1-extend-probe probe-<H+1>-<H'>-check.json`. The run fails
   unless it reaches the probe's head hash with a post-append probe of 0.
   On success, the manifest records `complete: true`.
4. Verify: run `replay-v2-p1-audit --from <replayHeadBefore+1>` on the
   target, and keep the manifest, credit and probe files with the target.

`internal/replay/engine_v2_p1extend_test.go` runs this procedure on a
synthetic 12-block chain. A 21,000-gas transfer into a fresh account in the
new range makes probe 1 record one precreate credit. Probe 2 records none
and reaches the head hash of the real append. The appended chain passes the
follower audit, and an extension interrupted after its first batch resumes
to the same head. The tests also cover these cases:

- a crash before completion, then a rerun;
- rules and record mismatches;
- appends that do not match their probe.

## Amsterdam after the history (2026-12-29)

A profile-1 genesis has two times: S = `shanghaiTime` = `cancunTime` =
`pragueTime` = `osakaTime`, and T = `amsterdamTime`, S <= T. Transactions run
under London before S, under Osaka from S on and under Amsterdam from T on.
Block form and system calls are the profile's own from block 0. With S at the
source's own fork and T after the source head the history runs under the rules
it was made under, so no repair pass, precreate or top-up is needed, and the
target has one block per source block.

The chain-94 source:

- S = 1774693790, the time of block 11,907,216 (`shanghaiBlock` in
  `params/chainspecs/mainnet.json`). The exact block is not measured: the
  source headers carry no fork fields, and no transaction with calldata and no
  creation lies between 11,902,493 (`pectraTime`) and 11,926,747 that could
  tell the difference. Shanghai is on at 11,928,121, where a creation pays
  EIP-3860's word gas.
- Its copy holds headers and bodies to the head, but state changes and
  receipts only to block 11,904,401. Above that the receipts root and the gas
  used of each header are the comparison.
- Two things came without a transaction and stay in the genesis alloc: the
  grant of block 7,601,200 (`0x4f88c44e...f091`) and the four Prague system
  contracts.

How to run it:

- Genesis: reserve mode with `--prelude-threshold` and `--no-topups`, no
  `--prelude-delta`. `--no-topups` takes the balances of the source's own
  genesis: the alloc of `mainnet_qmdb_staggered` holds top-ups for 624
  addresses that an earlier replay under later rules needed.
  `replay-p1-genesis` notes in the reward and moved-account files the source
  block that first pays an address or holds a transaction from or to it.
- Replay: `--p1-prelude-inline --fill-gaps=false` with both files as
  `--p1-prelude`. The funder transfers start the first source blocks with
  room, each no later than the block noted for its address. A transfer takes
  21,000 gas there. Those that would come too late go to prelude blocks; the
  log line `profile-1 prelude written` gives their number (`blocks`). Every
  run on the target needs the flag.
- A trial under another chain id differs where a contract checks signatures
  that hold the chain id.
- Comparison: for blocks before T each outcome is compared with the source
  receipt, field by field: status, gas used, logs. `p1Diag` counts
  `src_receipt_equal` and `src_receipt_diff_<fields>`, and the log names the
  first 1,000 differences. Where the source stored no receipts, the receipts
  root tells the same (`ReceiptMismatch`; the funder's gas is taken out).

## Block witness is opt-in (2026-12-10)

`replay-v2` no longer writes the per-block execution witness (state-read
stream) to the `BlockWitness` table unless `--block-witness` is given. No node
runtime reads that table; only the archive tools `n42-ancient` and
`n42-ancient-seal` do, and both accept a missing row. On the old-chain replay
target at height 14,741,720 (2026-12-10) `BlockWitness` was 56.5 GB of about
116 GB of tables, about half.

```bash
# default: no witness rows
n42 replay-v2 --source <src> --target <dst> ...
# with witness rows (as before)
n42 replay-v2 --source <src> --target <dst> ... --block-witness
```

To drop the witness from an existing target without replaying, use
`cmd/n42-drop-witness` through `scripts/replay-drop-witness.sh`. It opens the
source read-only (never written), copies every other table row for row
(DupSort tables with all duplicates, table flags read from the source env),
copies the other datadir entries byte for byte, creates `BlockWitness` empty,
and verifies per-table row counts and content hashes. It copies the consensus
tables (HotStuffState, vote stores) unchanged. Run it on a stopped copy of the
target (for example a reflink copy), owned by the same user: it opens the
source, which adds a reader slot to its `mdbx.lck`.

The whole run reads the source through one MDBX read transaction, so the copy
and the verify see the same snapshot even if a writer appeared after the
start-up holder check.

```bash
go build -tags nosqlite,noboltdb -o build/bin/n42-drop-witness ./cmd/n42-drop-witness
SRC=/data/target-datadir DST=/data/target-datadir.nowit scripts/replay-drop-witness.sh
# then: point the launcher at DST (chain-94 launcher: SRC=DST); no rename, SRC stays as the fallback
```

Output and completion marker:

- The tool builds the copy in the work dir `DST.drop-witness-partial` (a
  sibling of `DST`) and creates `DST` only by renaming that dir after the
  verify passed. `DST` must not exist or be empty.
- Just before the rename it writes the completion marker
  `DST/DROP_WITNESS_OK`: the verify report (per table rows, destination
  bytes and SHA-256, the source snapshot txn id), last line `VERIFY OK`.
- Before success is reported, the marker, every copied side file and every
  directory of the output are fsynced, and so is the parent directory after
  the rename.
- On any failure the tool removes the work dir and exits non-zero; `DST` is
  not created. A killed run leaves only `DST.drop-witness-partial`, with no
  marker. It is not usable: delete it. Both the tool and the script refuse to
  start while it exists.
- Use `DST` only if the marker exists and ends in `VERIFY OK`. The script
  checks this after the tool exits 0 and fails with exit 4 otherwise.

The script never moves or deletes the source; it fails if the source
`mdbx.dat` size or mtime changes during the run.

Do not swap the copy into the source path with `mv`. Start the node from
`DST` by pointing its launcher at it (the chain-94 gov5 launcher takes the
datadir from `SRC`, so set `SRC=DST`), and keep the original source
untouched as the fallback.

The chain-94 cutover source `t-final-nowit` predates the completion marker:
it was produced by the tool at bca34960, verified and accepted (evidence in
`/data/n42-build/release-chain94/nowit/`), and is not re-run. It has no
`DROP_WITNESS_OK` file. That is expected; do not reject it for the missing
marker. The marker check applies to copies made by this version of the
tool and script.

Archive tools on a witness-free DB. `n42-ancient` and `n42-ancient-seal` read
`BlockWitness` (`cmd/n42-ancient/main.go` `compareBlock`,
`cmd/n42-ancient-seal/main.go` seal loop):

- `n42-ancient verify --dir <era>` without `--deep` reads only the era files
  and works as before.
- `n42-ancient verify --deep --source <chaindata>` compares the era aux witness
  of each sampled block with the source `BlockWitness` row byte for byte. On
  a witness-free source it fails with `witness bytes mismatch` for every era
  sealed from the witness-bearing DB. Run `--deep` against the original
  witness-bearing DB (keep it, or a copy, until the deep verify is done), or
  only against an era store that was itself sealed from the witness-free DB.
- `n42-ancient-seal --seal` on a witness-free DB succeeds but writes aux era
  files without witness. Witness bytes that exist only in the dropped table
  are gone for good. If the archive must carry witnesses, seal from the
  witness-bearing DB before you drop the table. `--emit-hot` copies the
  (empty) table as usual.
- `n42-ancient ls`, `fetch` and `prune` do not read chaindata.

## Commands

`<secrets>` is a directory under `.n42-secrets`: chain 94 takes keys from there only.

```bash
# genesis (secret inputs, secret output)
replay-p1-genesis --std internal/testdata/profile1/standard_genesis.json \
  --pool-seed-file <secrets>/committee-pool-seed.hex \
  --validator-secrets-file <secrets>/validator-bls-secrets.json \
  --source <chain-94 datadir copy> --source-to <head> \
  --prefund-out reward-prefund.json --out <secrets>/p1-genesis-secret.json

# replay (QMDB; the target is bound as chain "private", profile n42)
n42 replay-v2 --source <src> --target <dst> --tree qmdb --chain mainnet_qmdb_staggered \
  --p1-genesis <secrets>/p1-genesis-secret.json \
  --p1-validator-keys <secrets>/validator-bls-secrets.json --from 1 --to <head>

# repair: pass, then rebuild the genesis with the funder, then replay with the prelude
n42 replay-v2 ... --p1-genesis <secrets>/p1-genesis-secret.json --p1-repair-out repair/delta1.json
replay-p1-genesis <same flags as above> --prelude-delta repair/delta1.json \
  --prelude-funder-key <secrets>/prelude-funder.key --out <secrets>/p1-genesis-r1.json
n42 replay-v2 ... --p1-genesis <secrets>/p1-genesis-r1.json \
  --p1-prelude repair/delta1.json --p1-prelude-funder-key <secrets>/prelude-funder.key

# follower audit of every block
n42 replay-v2-p1-audit --target <dst> --p1-genesis <genesis> --workers 16
```

The audit checks every block for:

- header round-trips in the RLP, proto and compact codecs;
- hotstuff `VerifyHeader` (profile-1 rules, CommitQC, seal, committee-evidence link) and the Round-1 header gate;
- the transactions and rewards roots;
- the committee evidence, verified against the pool public keys and compared byte for byte with the live pool's output.

## Live continuation

Each batch writes the consensus state a validator resumes from: view = head + 1, and locked QC = committed QC = the head's CommitQC. It also writes the head's executed result.

To continue, start the genesis validators on copies of the target with `--chain private --profile n42` and their BLS keys in the keystore, and give each of them two flags:

- `--consensus.vote-floor F`, with F above every view those keys ever signed, in any run;
- `--consensus.first-start-head <number>:0x<hash>`, the number and the hash of the replayed head.

By naming the hash the operator states three things that the program cannot check:

1. Every member of the chain starts from this head, or from a state derived from the run that starts here. Or some members go on in their old directories, and the conditions in docs/CHAIN94_OPERATOR_HANDOFF.md, section 2, hold.
2. Whatever any key signed above this head before is void: no directory that holds it is ever started again, and none of its blocks was given out as final.
3. F is above every view in which any of the keys signed anything, in any run.

The start checks the rest; a refused start ends nothing and gives no signature: the number and the hash are those of the head in the replay's mark, its CommitQC verifies, F is at least the view that a Timeout in the head's view leads to, and the directory holds no block, view, signature, floor or certificate beyond the head. It then ends the abstention in one write, with the CommitQC of the head as the lock, and removes the mark. So it works once for a directory; afterwards the member is one like any other. Remove both flags then. If they are left in the command, the head is ignored with a warning as long as the member has its vote record, and the start is refused once the record is lost. It can't be combined with `--consensus.floor-entry direct`.

The start is once for a key, not once for each copy of the output. Never put a copy of the output back for a key that has started. After all members have started, delete all copies of the unused output, or name them as such. A member that loses its directory after its start is lost: it gets a new directory and a floor alone.

The members continue at the first view from the floor on, with committee evidence and QCs. Below F they sign Timeouts, no votes. `replay-v2-p1-audit --from <head+1>` then checks the new blocks.

Continuing requires the hotstuff fix that counts the recovered committed head as imported. Without it, a validator set restarted together from its committed head never votes.

Lean-genesis trial (`--prelude-threshold 100`, same blocks, 2026-11-28): the genesis has 41 alloc accounts (4 system contracts, 36 balance-only accounts >= 100 N, the funder; 9,092 bytes) instead of 2,841 (283,920 bytes). 2,729 accounts (60,656.97 N) moved to the prelude and 1 zero-balance account was deleted. The prelude is 221 blocks with 16,122 transfers (13,478 + 2,729 addresses, 85 in both files, summed). A clean replay with delta 1 plus the moved file gives 191,885 ok / 24 status 0 / 2 dropped / 191,883 status_match; a repair pass on top records 2 more credits (1 top-up of 1.5113 N at block 1,136,027, 1 precreate at block 1,266,733) and then reproduces 191,888 / 23 / 0 / 191,886. The full-chain fixed-point iteration therefore needs the usual extra pass for the lean genesis.

### The views between the head and the floor

No block and no certificate of a chain continued this way has a view above the view L of the head's CommitQC and at or below the floor F: the first block comes above F. The setting below makes every node hold to that:

`--consensus.void-views <head number>:0x<head hash>:<L>:<F>`

- Every node of the chain gets the same value: validators, followers, late members, seeds.
- Certificates, votes and blocks of the views L+1 to F are refused by whatever road they come, and so is a message that carries such a certificate. Timeouts, NewViews and TCs of these views pass if their high QC is at or below L. The peer gets no strike. A counter (`n42_hotstuff_void_views_refused_total`) and one WARN a minute report the refusals.
- The data directory keeps the value from the first start with it, and it holds without the flag from then on. A start with another value is refused; no command changes or removes it.
- The start is refused if the directory holds a certificate, an own vote or a canonical block of these views, if the head's number, hash or L are not those that it has, or if `--consensus.vote-floor` is below F. The floor of a member is never below F.
- Each start prints `void views <L+1> to <F> after head <number>:<hash>`; compare the line of all nodes. A node that does not have the head yet says so, and stops with an error later if L turns out to be wrong.

## Snapshot bundle from a replay output (`--p1-tail-bundle`, 2026-12-05)

A snapshot bundle of pivot P needs header(P+1), whose Root is the state after P, and a commit QC reaching P+1. A replay output that ends at head H has neither. `--p1-tail-bundle <dir>` makes the bundle of H without live nodes, in three steps:

1. It stages the state of H in `<target>/p1-tail-bundle-<H>/`, fsynced along with its directory entry.
2. It appends and commits ONE empty tail block H+1. The block is sealed by leader(H+1), and every validator key signs its CommitQC at view H+1. The marker `QMDBMeta "p1_tail"` (pivot, tail, hashes, stage) is written in the same transaction.
3. It finishes the bundle (pivot H, anchor QC(H+1)) into `<dir>`. The staged files are checked against their recorded sha256 before they are linked.

After this, the output's head is H+1. Its continuation state is view H+2, locked on and committed at QC(H+1). The audit covers H+1.

### Empty-account counters in bundle.json

`bundle.json` (the manifest, format string unchanged) carries additive fields next to `accounts`, `storage_slots` and `qmdb_live_leaves`:

- `empty_counts_complete`: `true`, written only by a full export (limit 0) whose coverage check passed. It is absent otherwise.
- `empty_accounts`: state.jsonl rows with nonce 0, balance 0 and empty code (account leaf value `{0}`).
- `empty_accounts_with_storage`: those rows that have at least one storage slot.
- `retained_empty`: live empty-account leaves without a row (no state.jsonl row is written for them).

The three counters are written only together with `empty_counts_complete: true`; otherwise they are omitted. A reader (R4 at cutover, rs and n42-26 init) that finds no `empty_counts_complete` flag IGNORES the three empty counters and still accepts the bundle. The pin exporter (3fc75ccb) writes no flag, and there R4 is the gate: `accounts`, `storage_slots` and `qmdb_live_leaves`, each checked separately, with rs equal to n42-26. A reader refuses the bundle only when the flag is true and a counter is missing, or when the flag is true and `retained_empty` is not covered by rows. gov5's own reader reads the counters as 0 without the flag and exposes the flag as `Manifest.EmptyCountsComplete`.

export.out prints both numbers (and the retained count) after `live leaves`. When `retained_empty` is above 0, export.out and the `--p1-tail-bundle` log also carry a WARNING line that clients may compute different roots when one is touched. Older bundles import unchanged; the manifest reader ignores unknown fields.

With the marker present, the tool never signs again.
- `--p1-tail-bundle` only re-exports the same bundle, byte for byte, into an empty directory.
- A run with source blocks left to replay is refused.
- `--p1-extend` is refused.

### The replay's consensus record is not a vote journal

The record in a replay output holds the lock and the committed QC of the head and is marked as abstaining. A validator started on it signs nothing until it holds a commit of a view above its floor, made by the other members: the record cannot say what the key signed on the live chain. `--consensus.vote-floor` gives the floor. View reports of 2f+1 members can give one only in a start with `--consensus.floor-from-reports`, on a test network. Do not rely on the reports there: if enough members restart from the same replay output, their reports show the replayed head only, and the floor they give can lie below views the keys signed.

- One member that joins a running chain from a replay output gets the floor alone. The whole set that starts from the output gets floor and hash, as above. After a start with the floor alone the hash is refused as long as the member abstains; later the flag has no effect and is warned about.
- Beside the record lies the replay's own mark: number and CommitQC of the head. Every batch moves it. An output that an older version wrote, or that a member used, never gets it, also when a replay goes on in it. `hotstuff-inspect` prints it as `replayHead`.
- An output without the mark can't be started with the hash. If its record is not marked as abstaining either, every start of a validator on it is refused, because it can't be told from a record that lost what the key signed. Make the output again with a replay of this version. The record of a member that an older version started, and that has only followed the chain since, can read the same; start that member on a new data directory with a floor above every view its key may have signed.
- A validator's record that went on from there, or that a node wrote which only followed the chain, shows no signature of the key and no floor either. The validator then abstains as if the record were lost, until it holds a commit above its floor. A first start with floor 0, or with floor and hash, leaves its own mark in the record at once, so such a member can restart before its first signature.
- The same holds for a record with a floor in force and no signature that doesn't say that the floor came with a lock. An older version wrote it when it started a member by a floor alone, or when such a member's abstention had just ended. The validator abstains, and the floor stays the least value of a later one; `hotstuff-inspect` prints `noSignature`. A record at genesis, with no block above it, is left as it is.
- A `--consensus.vote-floor` that is still in the start command has no effect once the record has passed it, and is warned about. A floor above what the record covers binds. Remove the flag after the first start in either case.
- Floor 0 means "this key never signed". It is refused on such an output, because its blocks name views. Every floor must be above the highest stored view.

### Operator rule: keys that signed a tail

The marker protects only the tailed output itself. A key that signed a tail block at view H+1 must NEVER be used:

- by a fresh replay (same genesis and source) past H. That replay would sign a different block H+1;
- on a copy of the output taken before the tail;
- live without `--consensus.vote-floor` of at least H+2 (a floor must be above the highest stored view, here H+1; with `--consensus.first-start-head` at least VAT(H+1)). A node started from the tail bundle enforces at least VAT(H+2). With its own journal, a node continues from view H+2.

Never run the flag on a chain-94 output (the cutover freeze). The first real use on a replay output needs the coordinator's go, and it runs on a copy of the output, never the original.

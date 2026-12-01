# P1 includability check: completeness against execution (pin 9d2c521a)

The rule under audit (Profile 1, AM19): *a block that passes the vote-time
check MUST be importable*. The check is `CheckDeferredBlock`
(`internal/deferred_includable.go`). Import is `executeImportBlock`
(`internal/blockchain.go:2710-2800`), which runs `StateProcessor.Process`
(`internal/state_processor.go:129-387`) and then `ValidateState`.

This table lists every error that execution or import can return that makes
the block invalid on P1. P1 here is the standard genesis: Amsterdam
(Glamsterdam) at 0, BAL off, no Apos, and a `hotstuff.gasLimit` of 480M. For
each row it gives what excludes the error at vote time:

- **covered (file:line):** the check line that refuses it.
- **cannot occur:** the argument why a block that passed the check cannot
  produce it.
- **NOT COVERED:** a finding.

Tags mark the rows that the coordinator's final rule closes:

| Tag | Final-rule clause |
|---|---|
| [FR-credit] | no in-block credit |
| [FR-code] | sender with any code (designator included) refused; already in place |
| [FR-auth] | an authorization authority that is a sender refuses the block |
| [FR-floor] | the calldata floor and the 2^24 cap |
| **[NEW]** | not in the final rule |

Line numbers below refer to the files named in each section heading.

## Transaction level

Call path: `applyTransaction` (`state_processor.go:396-449`) → `ApplyMessage`
→ `TransitionDb` (`state_transition.go:617`) → `preCheck` (`:489-591`) →
`buyGas` (`:419-470`) → `transitionAmsterdam`
(`state_transition_amsterdam.go:83-204`).

An error here fails the block (`state_processor.go:291-297`).

### Sender and nonce (`state_transition.go`)

| # | Execution error (file:line) | Vote check |
|---|---|---|
| 1 | Sender recovery, chain id, signature: `AsMessage` (`state_processor.go:403`, `common/transaction/message.go:126`) | **covered:** `deferred_includable.go:167`, `:207-210`, same signer `MakeSignerWithTimestamp`. |
| 2 | `ErrNonceTooHigh` (`:492-494`) | **covered:** `:365-367`, contiguity from the parent state. Nothing in a block can lower a nonce. Import treats "nonce too high" as retryable, not bad (`blockchain.go:2781`). |
| 3 | `ErrNonceTooLow` (`:495-497`) | **NOT COVERED** for an authorization authority. An authorization sets the authority's nonce to `auth.Nonce+1` (`state_transition_amsterdam.go:358`); the check counts only the sender's own transactions. Self-sponsored authorizations are included. Tests: `TestP1AuthorizationBumpsSenderNonce`, fuzz. **[FR-auth]** |
| 4 | `ErrNonceMax` (`:498-500`) | **covered:** `:369-372`. |
| 5 | `ErrGasLimitTooHigh`, Osaka 2^24 on the limit (`:510-512`) | **cannot occur:** the clause is off under Glamsterdam. |
| 6 | `ErrGasLimitTooHigh`, 2^32−1 (`:513-515`) | **covered:** gas sum ≤ header gasLimit (`:229-232`), and P1 fixes gasLimit to 480M (`consensus/hotstuff/header_profile.go:473-476`). |
| 7 | `ErrSenderNoEOA`, EIP-3607 (`:519-524`) | **covered and stricter:** `:357-361` refuses any parent-state code, the designator included. Mid-block, an EOA can gain only a delegation designator (through an authorization), which execution accepts. **[FR-code]** |

### Fees, type and transaction shape (`state_transition.go`)

| # | Execution error (file:line) | Vote check |
|---|---|---|
| 8 | `ErrTipAboveFeeCap`, `ErrFeeCapTooLow` (`:529-536`, `:476-485`) | **covered:** `:247`, same `CheckEip1559TxGasFeeCap`. Fee-cap or tip overflow cannot occur: the fields are `uint256` and decode refuses more than 256 bits. |
| 9 | Blob rules and blob fee (`:541-590`; blob cost in `buyGas` `:439-442`) | **covered:** type 3 is refused (`:154-166`) and blob hashes are refused (`:233-236`). |
| 10 | P1 transaction type (`:546-557`) | **covered:** `:154-166`, same `CheckProfile1TxType`. |
| 11 | Set-code shape: create, empty list (`:579`, `:597-613`) | **covered:** `:254-263`. |

### Balance and gas purchase (`state_transition.go`, `buyGas`)

| # | Execution error (file:line) | Vote check |
|---|---|---|
| 12 | `buyGas` overflow, `ErrInsufficientFunds` (`:422-437`) | **covered:** overflow refusals at `:378-394`. |
| 13 | `buyGas` balance, `ErrInsufficientFunds` (`:445-448`) | **NOT COVERED** while credits count (`:276-299`, `:396-400`). A counted payment may not arrive in three ways: a value transfer to a fresh account out of gas on the 183,600 new-account state gas (`state_transition_amsterdam.go:273-279`); a set-code payment whose authorization charges halt the transaction (`:241-244`); a payee delegated earlier in the block whose code reverts (also row 3). Tests: `TestP1CreditToFreshAccountIsNotDelivered`, `TestP1CreditFromHaltedSetCodeTxIsNotDelivered`, `TestP1CreditToInBlockDelegatedPayeeReverts`, fuzz. **[FR-credit]** A delegated authority's code can also drain it mid-block, but that needs an in-block authorization, so row 3 applies. **[FR-auth]** |
| 14 | `CheckGasAmsterdam`, `common.ErrGasLimitReached` (`:452-457`) | **covered:** gas sum ≤ gasLimit (`:229-232`). The pool's two counters only accrue amounts ≤ each transaction's gas limit (`common/gaspool.go:96-117`). |

### Amsterdam transition (`state_transition_amsterdam.go`)

| # | Execution error (file:line) | Vote check |
|---|---|---|
| 15 | `ErrIntrinsicGas` (`:97-103`) | **covered:** `:267-273`, same `IntrinsicGas` with the same flags. |
| 16 | `ErrFloorDataGas`, calldata floor EIP-7623/7976 (`:104-110`) | **NOT COVERED.** Tests: `TestP1FloorDataGasNotChecked`, fuzz. **[FR-floor]** |
| 17 | `ErrFloorDataGas`, `max(intrinsic, floor) > 2^24` (`:111-115`) | **NOT COVERED.** Tests: `TestP1FloorAboveTxCapNotChecked`, fuzz. **[FR-floor]** |
| 18 | `ErrMaxInitCodeSizeExceeded`, 131,072 (`:116-118`) | **covered:** `:264` `CheckProfile1InitCode`, same limit. |
| 19 | `ErrInsufficientFundsForTransfer` (`:119-123`) | **covered** by the worst case: the balance is at least gas·feeCap + value, and `buyGas` takes gas·price ≤ gas·feeCap. The credit exception of row 13 applies. **[FR-credit]** |
| 20 | Negative state or execution gas invariants (`:146-154`) | **cannot occur:** internal accounting invariants. Not provable from the check; never hit by the fuzz. |
| 21 | `ChargeGasAmsterdam` (`:167-169`) | **covered:** gas sum (row 14). |
| 22 | Authorization list contents (`:304-372`) | **No error path.** Invalid authorizations are skipped and a charge failure halts the transaction. The consequences are rows 3 and 13. |
| 23 | `FinalizeTx` (`state_processor.go:418-420`) | **cannot occur** from transaction content: a state-writer failure, i.e. internal. |

## Block level

### Block start and system calls (`internal/blockhelp.go`)

| # | Import error (file:line) | Vote check |
|---|---|---|
| 24 | `ProcessExecutionBlockStart` (`:270-275`). The EIP-4788 and EIP-2935 calls (`:234-266`, `:318-345`) ignore call errors; only `FinalizeTx` can fail. | **cannot occur:** no error from transaction content. |
| 25 | Deposit request parsing, `CollectDepositExecutionRequests` (`:150`, `:402`) | **cannot occur:** the deposit contract is the mainnet default address (`params/config.go:454-459`), which has no code in the P1 genesis, so no transaction can emit a log there. |
| 26 | 7002/7251 system call: empty code or call error (`:350-380`, `SysCallContract` `:70-127`) | **cannot occur (argued):** the canonical contracts have code that no transaction can remove (EIP-6780 SELFDESTRUCT, `vm/instructions.go:963`). The dequeue call does not revert on user-written queue state. The fuzz sends random requests with value to both and never hit it. |

### Process and Finalize (`internal/state_processor.go`)

| # | Import error (file:line) | Vote check |
|---|---|---|
| 27 | BAL hash (`:322-334`) | **cannot occur:** BAL is inactive on P1, and the header rule refuses `BlockAccessListHash` (`consensus/hotstuff/header_profile.go:460`). |
| 28 | Header gasUsed (`:318`) and `VerifyRequestsHash` (`:340-344`) | **cannot occur:** both are skipped under deferred execution (`internal/blockhelp.go:433`). The parent's values are compared by `checkDeferredHeader`, identically at vote (`deferred_includable.go:82`) and at import (`blockchain.go:2735-2759`). |
| 29 | `Finalize` (`:362`) | **cannot occur:** the reward function returns nothing without Apos (`consensus/apos/consensus.go:108-111`). The dev reward only credits. The state-root compare is skipped under deferred execution (`consensus/hotstuff/adapter.go:869-874`). |
| 30 | `checkProfile1Rewards`: withdrawalsRoot against executed and body rewards (`:367`, `profile1_rewards.go:27-42`) | **NOT COVERED** **[NEW]**. The vote checks only that the field is present (`consensus/hotstuff/header_profile.go:452`). On P1 the rewards are the fixed dev reward to coinbase and faucet, so the check could compute them. Test: `TestP1VoteCheckDoesNotVerifyRewardsRoot`. |

### Import pipeline (`internal/blockchain.go`, `internal/block_validator.go`)

| # | Import error (file:line) | Vote check |
|---|---|---|
| 31 | `ValidateBody` transactions root (`blockchain_insert.go:104`, `block_validator.go:148-152`) | **NOT COVERED** **[NEW]**. The vote checks the transactions it received but never binds them to `header.TxHash`, and the wire decode keeps the sender's header (`common/block/block.go:207-221`). A leader can show followers a passing body under a header that commits to another body; the votes go to the header hash. Test: `TestP1VoteCheckDoesNotBindBodyToTxRoot`. |
| 36 | `ValidateBody` body verifier keys (`blockchain_insert.go:104`, `block_validator.go:67` -> `validateBodySignatures` `:120-131`, `bls.PublicKeyFromBytes` at `:127`) | **NOT COVERED** **[NEW]**, found by the header/body fuzz. The body's `Verifiers` list travels in both block encodings (`common/block/block.go:175`, `body.go:56-63`) and is outside the header hash. A malformed or infinite BLS key passes the vote and fails import. |
| 32 | `ValidateBody` P1 types (`block_validator.go:153-162`) | **covered:** `deferred_includable.go:154-166`. |
| 33 | `ValidateState` (`blockchain.go:2797`) | **cannot occur:** skipped under deferred execution (`block_validator.go:174-179`). |
| 34 | Parallel processor (`blockchain.go:2763-2768`; strict at `parallel_processor.go:533-536`) | **Same rules assumed:** the same transaction semantics, not separately fuzzed. |
| 35 | Internal errors, state-reader errors, "nonce too high" (`blockchain.go:2772-2786`) | **cannot occur as bad:** treated as retryable, not marked bad. There is no panic recover in `Process`/`executeImportBlock`; a panic crashes the node rather than invalidating the block. |

## Differential fuzz

`internal/profile1_includability_fuzz_test.go`, `TestP1IncludabilityDifferentialFuzz`.

- **Property:** `deferredTxPlan` + `checkSenderStates` pass on the parent
  state ⇒ block start, `ApplyTransaction` per transaction, and block end all
  run without error (the `StateProcessor.Process` order).
- **Run length:** short by default (300 blocks, about 0.2 s). Set the block
  count with `N42_ISOUND_FUZZ_BLOCKS` and the seed with
  `N42_ISOUND_FUZZ_SEED`.
- **Generator:** adversarial, with a per-block adversity level of 0, 0.05,
  0.15 or 0.4. It covers:
  - transaction types 0, 1, 2 and 4;
  - gas at intrinsic−1, intrinsic, floor−1, floor, 21,000, 204,600, 2^24+1,000, the block's remaining gas and remaining+1;
  - fee cap at base−1, base, 2·base and 3·base, with tip 0, 1, cap or cap+1;
  - values at the sender's balance edge (±1);
  - calldata: none, random, all zero, 100-2,100 bytes, and 262-272 KB;
  - nonce gaps, duplicates and lows;
  - genesis balances of absent, 1 wei, exactly 21,000·feeCap, one wei less, 1 ether and 100 ether;
  - fresh recipients, plus reverting, value-forwarding, draining, SELFDESTRUCT, 7002 and 7251 contracts;
  - a genesis-delegated EOA as sender and as recipient;
  - creations with deploy sizes 1, 24,576, 65,536 and 65,537 and initcode of 131,072 and 131,073 bytes;
  - 1-4 authorizations per set-code transaction: authorities that send in the block, self-sponsored, right/±1 nonces, chain id own, 0 or wrong, delegating to revert, drain, forward or clear;
  - fund-then-spend chains (the sender of a later transaction is the payee of an earlier one).
- **Triage:** each violation is minimized by greedy transaction removal and
  classified by the candidate rule that would refuse it.

### Results

| Check | Blocks (seeds) | Passed the check | Wall time | Violations |
|---|---|---|---|---|
| Pin | 200,000 (20261201) | 54,017 | 1 m 29 s | 4,512 |
| Final rule (experiment) | 1,000,000 (seeds 1-4, 250k each) | 149,826 | about 2 min per 250k, run in parallel | **0** |

Pin violations, by error and the rule that would refuse them:

| Raw class | Blocks | Closed by |
|---|---|---|
| nonce too low | 2,881 | authority-is-sender |
| floor data gas | 1,521 | floor |
| insufficient funds | 110 | credit (payment to a fresh account out of gas on new-account state gas; payment by a halted set-code transaction), some also authority |

Every pin violation is explained by one of the three rules; nothing
unexplained was found. The final-rule experiment (no credit, the authority
rule and the floor rule; branch `test/p1-includability-final-rule-fuzz`,
`internal/deferred_includable.go`) produced no violation.

Rows 30 and 31 are header and body rules that are outside this fuzz's
scope; the header/body fuzz below covers them.

## Header and body mutation fuzz

`internal/profile1_includability_hdrfuzz_test.go`,
`TestP1IncludabilityHeaderBodyFuzz`. Block 1 on the 8-second V1 genesis
(`v1GenesisJSON`), with the world of the transaction fuzz added to its alloc.

- **Leader model:** malicious. Every mutated header is re-sealed with the
  leader's BLS key; 1 block in 20 is left unsealed as a control.
- **Vote side:**
  - `HotStuff.StaticHeaderCheck` (`consensus/hotstuff/header_profile.go:426-434`, the
    engine part of `profile1VoteHeaderCheck`, `deferred_includable.go:57-62`), with the
    clock at the header's time;
  - `deferredTxPlan` + `checkSenderStates` on the body as received;
  - plus `fzVoteBinding`, which is nil at the pin.
- **Import side:**
  - `VerifyHeader` (`adapter.go:423`, run by `VerifyHeaders` at `blockchain.go:2202`);
  - `ValidateBodyContent` (`block_validator.go:109-118`, the content part of
    `ValidateBody` at `blockchain_insert.go:104`);
  - execution (block start, `ApplyTransaction`, block end);
  - `checkProfile1Rewards` (`state_processor.go:367`).
- **Left out of both sides:** `checkDeferredHeader` (`deferred_includable.go:82`,
  import at `blockchain.go:2735-2759`). It is the same function on both sides, so the
  deferred fields (stateRoot, receiptsRoot, logsBloom, gasUsed) are not mutated.
- **Mutations:** one or two per block, and a third of the blocks are empty:
  - body:
    - drop, add, swap or reorder a transaction under the unchanged header;
    - change the reward list;
    - a malformed verifier key;
    - an 8.5 MB transaction (EIP-7934 size), committed in the tx root;
  - header:
    - txHash, withdrawalsRoot (changed or absent) and requestsHash absent;
    - ommersHash, blob gas fields (set or absent), blockAccessListHash;
    - extraData (tail length, view), gasLimit (±1, 0, +2^32), timestamp,
      baseFee ±1, coinbase, difficulty, mixHash, nonce, number, slotNumber,
      parentBeaconRoot, mobileRegistryRoot.
- **Property:** the vote passes ⇒ import succeeds.
- **Run:** `N42_ISOUND_HFUZZ_BLOCKS` (default 200) and `N42_ISOUND_FUZZ_SEED`;
  100,000 blocks take about 1.5 min.

### Results

| Check | Blocks (seed) | Passed the vote | Violations |
|---|---|---|---|
| Pin | 100,000 (20261201) | 17,240 | 8,574 (8,246 header/body; 328 the known transaction classes) |
| Final rule + body binding (experiment) | 100,000 × 2 (20261201, 7) | 7,770 / 7,807 | **0** |

**Refused at the vote and at import (agree):** baseFee, blob gas, blob gas
absent, blockAccessListHash, coinbase, difficulty, gasLimit, mixHash, nonce,
number, ommersHash, requestsHash absent, withdrawalsRoot absent, and every
unsealed header.

**Accepted at both:** extraData tail and view, timestamp, slotNumber,
mobileRegistryRoot, and an absent parentBeaconRoot at block 1, within the
ranges mutated. At block 1 neither side rejects a random mobileRegistryRoot.
This is consistent between the two sides, so it is not a soundness gap.
Whether these fields should be pinned is a separate question.

The harness engine has the genesis committee pool set. At block 1 there is
no parent evidence, so a non-zero parentBeaconRoot is refused on both sides
(`adapter.go:572-573`), and nil or zero is accepted on both.

**parentBeaconRoot past block 1** (`TestP1ParentBeaconRootMutationRefusedAtVoteAndImport`,
`internal/profile1_includability_pbr_test.go`, pin). The test builds an honest
chain of 256 blocks with commit QCs. At each of blocks 2-256 it re-seals the
header with parentBeaconRoot set to one of:

- absent or zero;
- the right value with one bit flipped;
- random;
- an older block's evidence;
- evidence over the wrong parent hash;
- evidence at the wrong height;
- evidence over another receipts root.

All 2,039 mutations were refused by the vote (`StaticHeaderCheck`) and by
import (`VerifyHeader`), both with the committee-evidence link error
(`adapter.go:557-577`). None passed either side, and the run takes 9 s.

**Pin violations from header and body mutation.** Every class is named by
the field and the import check that refuses it. These are the new binding
stages:

| Proposed stage id | Field | Import check that refuses (file:line) | Pin blocks |
|---|---|---|---|
| `body_tx_root` | `header.TxHash` versus the body transactions (drop/add/swap/reorder, or a changed txHash) | `ValidateBody` -> `validateBodyTxs`, `block_validator.go:149-152` (from `blockchain_insert.go:104`) | 3,167 |
| `body_rewards_root` | `header.WithdrawalsHash` versus the executed rewards, and versus the body reward list | `checkProfile1Rewards`, `profile1_rewards.go:34-41` (from `state_processor.go:367`) | 3,374 |
| `body_verifier_keys` | body `Verifiers` (not in the header) | `ValidateBody` -> `validateBodySignatures`, `block_validator.go:127` (from `:67`) | 1,705 |

The rest of the pin violations are the known transaction classes (nonce from
an authorization, floor, credit), which ride on any mutation.

**EIP-7934 (RLP size cap).** P1 has no block size rule on either side; the
cap is enforced only on eth-el and Engine API paths
(`internal/ethel/block_size.go`, `internal/api/engine_payload_validation.go:164`).
At the pin an 8.5 MB zero-calldata transaction passes the vote (the intrinsic
gas is 34 M) and fails import on the floor (544 M), so it is row 16, not a
size class.

Under the final rule the floor bounds a block's data: 64 gas per calldata or
access-list byte and 480 M block gas give at most about 7.5 MB, below the
8 MiB cap. Authorizations cost more per byte. No size rule is needed for
soundness; if the standard adopts EIP-7934, the vote and import must apply it
together.

**Experiment rule.** On branch `test/p1-includability-final-rule-fuzz`,
`checkDeferredBodyBinding` (`internal/deferred_includable.go`) runs at the
vote right after the header check and does two things:

1. `ValidateBodyContent`: verifier keys, the tx root and P1 types.
2. `checkProfile1Rewards` against the fixed P1 rewards (dev reward to the
   coinbase and the faucet, mirroring `adapter.go:812-822`) and the body list.

With it, plus the transaction final rule, both seeds gave 0 violations.
The transaction fuzz rerun on the same branch (200,000 blocks, seed
20261201, 29,992 passed) also gave 0 violations.

## Panics on P1 import (v1.5 item)

No panic is reachable from known block or transaction content in
`Process`/`ApplyTransaction` on P1:

- **The fuzz:** neither fuzz hit a panic. That covers over 1.2 M transaction-fuzz
  blocks and 300 k header/body blocks, with panics on both sides caught as
  test-only findings.
- **State transition and processor:** no `panic(` in
  `internal/state_transition*.go`, `state_processor.go` or `blockhelp.go`
  (the system calls). The only content-indexed access is the blob versioned
  hash (`state_transition.go:574`), and type 3 is refused on P1.
- **EVM:** the only explicit panics in `internal/vm` are:
  - the jump table construction checks (`jump_table.go:91,100`, at init);
  - `absint_cfg_proof_gen.go`, which is not on the execution path.

  The P1 precompile set is the Osaka set (`contracts.go:205-223`). Its
  backends (`crypto/bn256`, `crypto/bls12381`, `crypto/kzg`, gnark-crypto,
  secp256k1) have no explicit panics; modexp lengths are capped by EIP-7823.
- **State:** the panics in `modules/state` are not reachable from content:
  - `intra_block_state.go:1212`: a bad revert id, a programming error;
  - `:1628/1634/1850/1864`: root computation or DB failures;
  - `journal.go:74`: a journal entry type without a record form.

**Residual risk.** An implicit runtime panic (index or nil) in N42-specific
code, for example the EIP-8037 state gas or the deferred pipeline, is not
excluded by a grep. There is no `recover` anywhere on the import path or in
the HotStuff engine. A panic would crash every honest node on the same block,
and the restart would replay it, so the chain halts in a crash loop. Per the
ruling no recover is added. A fuzz of the precompile inputs and of EIP-8037
edge cases on P1 is the v1.5 follow-up.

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

Rows 30 and 31 are header and body rules that are outside the fuzz's scope;
the generator varies transactions only.

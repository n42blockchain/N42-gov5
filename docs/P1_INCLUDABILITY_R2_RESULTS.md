# P1 includability vectors, round 2: gov5 results

Vectors: n42-rs `8dc6fa2d4`, `crates/n42/engine-types/testdata/p1_includability_vectors.json`
(schema `n42-p1-includability-vectors-2`, 131 vectors, 30 accept / 101 refuse), copied byte-exact to
`internal/testdata/profile1/p1_includability_vectors_r2.json`. Rule: rs `docs/P1_INCLUDABILITY_DRAFT.md`
at the same commit. Harness: `TestP1IncludabilityVectorsR2`
(`internal/consensus/hotstuff/profile1_includability_r2_test.go`).

## Summary

| gov5 base | PASS | FAIL |
|---|---|---|
| `test/p1-includability-vectors` 830adf73 (before the slot-5 rule) | 128 | 3: `refuse_body_zkproof` (slot 5, expected) + the two fee-width vectors |
| merged with `test/p1-includability-vectors` a5322dce (final-rule 9b537ccf: slot-5 absent-only) | 129 | 2: the two fee-width vectors |
| merged with `test/p1-includability-vectors` 03fee42d (final-rule a3e8882a: 128-bit fee check) | **131** | 0 |

From the first to the second run only `refuse_body_zkproof` changed (accept -> refuse/body_zkproof at vote and
import); from the second to the third only the two fee-width vectors (accept -> refuse/tx_decode at vote and import,
`internal.ErrProfile1FeeWidth`). r1 stays 74/74 on every base.
Every accept vector imports; no vector passes the vote check and fails the import.

## What runs

Per vector, as a whole block, in a follower's order:

1. `block_size`: the block stream cap, `encoder.DecodeWithMaxLengthLimit` with `MaxBlockChunkSize` set by
   `encoder.SetMaxBlockBytes(maxBlockBytes)` (as `node/profile1_limits.go`).
2. The wire decode, `block.Block.DecodeRLP` (decodes every transaction). gov5's encoding of each vector's block is
   asserted to be exactly `blockBytes` long.
3. `payload_header`: gov5 keys the verdict and the vote by `keccak(rlp(header))` (`sync/rpc_block_push.go`
   `p1Verdicts.put(blk.Hash())`, `consensus/hotstuff/service.go` `OutputExecuteBlock`); compared against
   `votedBlockHash` as that lookup does.
4. `committee_evidence`: **emulated** (see below).
5. `internal.(*BlockChain).CheckDeferredBlock` on a real BlockChain (memdb) with the HotStuff engine:
   `VoteGateHeaderCheck` (every import header rule plus the clock bound), the binding stage, the deferred fields
   against the stored execution of the parent, `deferredTxPlan`, `checkSenderStates`.

Import (soundness half): `HotStuff.VerifyHeader`, `BlockValidator.ValidateBodyContent`, `StateProcessor.Process`
on the parent state (execution, Finalize rewards, `checkProfile1Rewards`). Since the r3.1 update the import also runs
`ValidateBody` and the deferred-field comparison in the node's order (see `docs/P1_INCLUDABILITY_R3_RESULTS.md`);
the table below is regenerated with it, so the `refuse_deferred_*` rows now refuse at import.

Harness setup (the vectors leave it to each client):

- Seal: the vectors carry 96 zero bytes ("not checked"). The engine has one validator whose address is the
  vector's coinbase, and the header hash is entered in the engine's verified-seal cache, so
  `verifyProfile1Seal` returns at its cache hit; every other header rule runs.
- Parent hash: a label hash, not the hash of any header. The parent header is stored under it (`SetHash`);
  its execution result and the applied marker are written under the hash a store re-read recomputes.
- Committee link: gov5 derives `ParentBeaconRoot` as Blake3 of the parent's committee evidence rebuilt by the
  BLS pool (`adapter.go` `parentBeaconRootFromHeader`). No evidence hashes to the vectors' label link, so the
  engine runs without a pool and the harness makes gov5's comparison against `parent.committeeLink`.
- Chain: the standard genesis config with the vectors' `blockIntervalMs` 8000 and genesis timestamp; the
  four system contracts (EIP-2935/4788/7002/7251) from the standard genesis are added to `parentState`;
  the reward function is the P1 no-op of `apos.DoReward` (no Apos config).

## Failures

None on the current base (131/131). Resolved on the way:

- `refuse_tx_decode_fee_wider_than_128_bits`, `refuse_tx_decode_fee_near_2_256_over_gas` (gov5 bug against the
  final rule, fixed by final-rule a3e8882a). The draft (section 3.2, `balance` row) refuses a fee field wider than
  128 bits at `tx_decode`; gov5's decoder holds fee caps in 256 bits (`common/transaction/dynamic_fee_tx.go:34-35`,
  `GasTipCap`, `GasFeeCap *uint256.Int`), so before a3e8882a it accepted both blocks at the vote check and imported
  them (a live split with rs, which refuses at decode). a3e8882a adds `internal.ErrProfile1FeeWidth` at vote
  (`deferredTxPlan`), import (`validateBodyTxs`), builder, pool and miner. Draft wording point that remains: the
  128-bit bound sits only in the `balance` prose; the `tx_decode` row should state it.
- `refuse_body_zkproof` (slot 5): accepted on 830adf73 (no rule), refused since final-rule 9b537ccf
  (`internal.ErrProfile1BodyZkProof`).

## Id mappings added in round 2

| Draft id | gov5 error |
|---|---|
| `block_size` | `encoder.DecodeWithMaxLengthLimit` "message length %d exceeds max chunk size" |
| `payload_header` | no error: block hash != voted hash (gov5 never answers the voted hash) |
| `header_form` | hotstuff `ErrProfile1Extra`, `ErrProfile1QC`, `ErrProfile1Difficulty/Nonce/MixHash/OmmersHash`, `ErrProfile1WithdrawalsRoot`, `ErrProfile1RequestsHash`, `ErrProfile1BlobGas`, `ErrProfile1Element22`, `ErrProfile1GasLimit`; "missing MobileRegistryRoot" and "SlotNumber ..." (`adapter.go`, no sentinel); a header RLP decode error |
| `header_link` | `consensus.ErrUnknownAncestor` (CheckDeferredBlock answers retry: gov5 withholds the vote), "parent %x has height" (no sentinel), `ErrProfile1TimeOffGrid`, `ErrProfile1TimeBeforeParent`, `ErrProfile1TimeFuture`, `ErrProfile1BaseFee` |
| `committee_evidence` | "ParentBeaconRoot mismatch ... committee-evidence link broken" (`adapter.go`, no sentinel; emulated here) |
| `deferred_fields` | internal reason `deferred_result` (checkDeferredHeader messages, no sentinel), `internal.ErrDeferredRequestsHash`, "gasUsed %d exceeds gasLimit" (B13, `adapter.go`, no sentinel) |
| `tx_root`, `rewards_root`, `rewards_body` | `internal.ErrDeferredBinding` with the rule name; import: "transaction root hash mismatch", `internal.ErrProfile1Rewards` |
| `body_verifiers` | `internal.ErrProfile1BodyVerifiers`; the RLP decode error in `(block.blockRLP).Verifiers` (rs's 48-byte entry does not decode as gov5's `Verify` struct, so gov5 refuses at decode) |
| `body_zkproof` | `internal.ErrProfile1BodyZkProof` |
| `tx_decode` | an RLP decode error outside the header/body fields (from `decodeBlockTxs`); `internal.ErrProfile1FeeWidth` (a fee field wider than 128 bits) |

The per-transaction ids keep r1's mapping (`p1InclGov5ID`), repeated as `p1R2TxID`.

## Re-running with a later round

```bash
mkdir -p /data/blockchain/gov5-work/tmp/inclr2
GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp/inclr2 GOTMPDIR=/data/blockchain/gov5-work/tmp/inclr2 \
N42_P1_INCL_VECTORS=/abs/path/p1_includability_vectors_r3.json \
N42_P1_INCL_VECTORS_SHA256=<published sha256> \
N42_P1_INCL_RESULTS_MD=/abs/path/results.md \
go test -count=1 -tags nosqlite,noboltdb ./internal/consensus/hotstuff/ -run TestP1IncludabilityVectorsR3 -v
```

Since round 3 the overrides apply to `TestP1IncludabilityVectorsR3` (the newest round); `TestP1IncludabilityVectorsR2`
always runs its pinned file. Round 3 results: `docs/P1_INCLUDABILITY_R3_RESULTS.md`.

Schema `n42-p1-includability-vectors-2` or later is accepted. With an override the count pins are off, and every
mismatch not in `p1R2Known` fails the test and is listed in the log and the table.

## Per-vector table (current base)

| # | Vector | Expected | Expected set | gov5 vote | gov5 stage | gov5 import | Result |
|---|---|---|---|---|---|---|---|
| 1 | `accept_empty_block` | accept | - | accept | - | accept | PASS |
| 2 | `accept_one_transfer` | accept | - | accept | - | accept | PASS |
| 3 | `accept_legacy_eip155` | accept | - | accept | - | accept | PASS |
| 4 | `refuse_tx_decode` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 5 | `refuse_tx_type_blob` | refuse | `tx_type` | refuse/tx_type | check | refuse/tx_type | PASS |
| 6 | `refuse_tx_type_altsig` | refuse | `chain_id`, `tx_decode`, `tx_type` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 7 | `refuse_signature_y_parity_2` | refuse | `signature`, `tx_decode` | refuse/signature | check | refuse/signature | PASS |
| 8 | `refuse_tx_unknown_type_byte` | refuse | `tx_decode`, `tx_type` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 9 | `refuse_chain_id` | refuse | `chain_id` | refuse/chain_id | check | refuse/chain_id | PASS |
| 10 | `refuse_legacy_without_chain_id` | refuse | `chain_id` | refuse/chain_id | check | accept | PASS |
| 11 | `refuse_signature_high_s` | refuse | `signature` | refuse/signature | check | refuse/signature | PASS |
| 12 | `accept_priority_fee_equal_fee_cap` | accept | - | accept | - | accept | PASS |
| 13 | `refuse_priority_fee_above_fee_cap` | refuse | `priority_fee_above_fee_cap` | refuse/priority_fee_above_fee_cap | check | refuse/priority_fee_above_fee_cap | PASS |
| 14 | `accept_fee_cap_equal_base_fee` | accept | - | accept | - | accept | PASS |
| 15 | `refuse_fee_cap_below_base_fee` | refuse | `fee_cap_below_base_fee` | refuse/fee_cap_below_base_fee | check | refuse/fee_cap_below_base_fee | PASS |
| 16 | `refuse_empty_authorization_list` | refuse | `empty_authorization_list` | refuse/empty_authorization_list | check | refuse/empty_authorization_list | PASS |
| 17 | `accept_initcode_at_cap` | accept | - | accept | - | accept | PASS |
| 18 | `refuse_initcode_over_cap` | refuse | `initcode_size` | refuse/initcode_size | check | refuse/initcode_size | PASS |
| 19 | `refuse_nonce_max` | refuse | `nonce_max` | refuse/nonce_max | check | refuse/nonce_max | PASS |
| 20 | `accept_intrinsic_transfer_exact` | accept | - | accept | - | accept | PASS |
| 21 | `refuse_intrinsic_transfer_short` | refuse | `floor_gas`, `intrinsic_gas` | refuse/intrinsic_gas | check | refuse/intrinsic_gas | PASS |
| 22 | `accept_intrinsic_self_transfer_exact` | accept | - | accept | - | accept | PASS |
| 23 | `refuse_intrinsic_self_transfer_short` | refuse | `floor_gas`, `intrinsic_gas` | refuse/intrinsic_gas | check | refuse/intrinsic_gas | PASS |
| 24 | `accept_floor_gas_exact` | accept | - | accept | - | accept | PASS |
| 25 | `refuse_floor_gas_short` | refuse | `floor_gas` | refuse/floor_gas | check | refuse/floor_gas | PASS |
| 26 | `accept_intrinsic_access_list_exact` | accept | - | accept | - | accept | PASS |
| 27 | `refuse_intrinsic_access_list_short` | refuse | `intrinsic_gas` | refuse/intrinsic_gas | check | refuse/intrinsic_gas | PASS |
| 28 | `accept_intrinsic_authorization_exact` | accept | - | accept | - | accept | PASS |
| 29 | `refuse_intrinsic_authorization_short` | refuse | `intrinsic_gas` | refuse/intrinsic_gas | check | refuse/intrinsic_gas | PASS |
| 30 | `accept_execution_gas_at_cap` | accept | - | accept | - | accept | PASS |
| 31 | `refuse_execution_gas_over_cap` | refuse | `execution_gas_cap` | refuse/execution_gas_cap | check | refuse/execution_gas_cap | PASS |
| 32 | `accept_block_gas_at_limit` | accept | - | accept | - | accept | PASS |
| 33 | `refuse_block_gas_over_by_one` | refuse | `block_gas` | refuse/block_gas | check | accept | PASS |
| 34 | `refuse_three_170m_transfers` | refuse | `block_gas` | refuse/block_gas | check | accept | PASS |
| 35 | `accept_two_170m_one_140m` | accept | - | accept | - | accept | PASS |
| 36 | `accept_relayed_authorization` | accept | - | accept | - | accept | PASS |
| 37 | `refuse_authority_then_sender` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse/nonce | PASS |
| 38 | `refuse_sender_then_authority` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | accept | PASS |
| 39 | `refuse_sender_then_authority_next_nonce` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | accept | PASS |
| 40 | `refuse_self_sponsored_authorization` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse/nonce | PASS |
| 41 | `refuse_self_sponsored_authorization_alone` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | accept | PASS |
| 42 | `accept_unrecoverable_authorization_ignored` | accept | - | accept | - | accept | PASS |
| 43 | `refuse_sender_with_code` | refuse | `sender_code` | refuse/sender_code | check | refuse/sender_code | PASS |
| 44 | `refuse_delegated_sender` | refuse | `sender_code` | refuse/sender_code | check | accept | PASS |
| 45 | `refuse_delegated_sender_second` | refuse | `sender_code` | refuse/sender_code | check | accept | PASS |
| 46 | `accept_nonces_contiguous` | accept | - | accept | - | accept | PASS |
| 47 | `accept_nonces_interleaved` | accept | - | accept | - | accept | PASS |
| 48 | `refuse_nonce_gap_first` | refuse | `nonce` | refuse/nonce | check | refuse/nonce | PASS |
| 49 | `refuse_nonce_too_low` | refuse | `nonce` | refuse/nonce | check | refuse/nonce | PASS |
| 50 | `refuse_nonce_duplicate` | refuse | `nonce` | refuse/nonce | check | refuse/nonce | PASS |
| 51 | `refuse_nonce_gap_later` | refuse | `nonce` | refuse/nonce | check | refuse/nonce | PASS |
| 52 | `refuse_nonce_unknown_sender` | refuse | `balance`, `nonce` | refuse/nonce | check | refuse/nonce | PASS |
| 53 | `accept_balance_exact` | accept | - | accept | - | accept | PASS |
| 54 | `refuse_balance_one_wei_short` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 55 | `accept_balance_two_transactions_exact` | accept | - | accept | - | accept | PASS |
| 56 | `refuse_balance_two_transactions_one_wei_short` | refuse | `balance` | refuse/balance | check | accept | PASS |
| 57 | `accept_balance_worst_case_at_fee_cap` | accept | - | accept | - | accept | PASS |
| 58 | `refuse_balance_worst_case_at_fee_cap` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 59 | `refuse_fund_then_spend` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 60 | `refuse_fund_then_spend_partial` | refuse | `balance` | refuse/balance | check | accept | PASS |
| 61 | `accept_spend_then_receive` | accept | - | accept | - | accept | PASS |
| 62 | `accept_binding_consistent` | accept | - | accept | - | accept | PASS |
| 63 | `accept_binding_empty_block` | accept | - | accept | - | accept | PASS |
| 64 | `accept_block_size_at_cap` | accept | - | accept | - | accept | PASS |
| 65 | `refuse_block_size_one_over` | refuse | `block_size` | refuse/block_size | stream | refuse/block_size | PASS |
| 66 | `refuse_header_form_ommers_hash_empty_list` | refuse | `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 67 | `refuse_header_form_difficulty` | refuse | `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 68 | `refuse_header_form_gas_limit` | refuse | `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 69 | `refuse_header_form_blob_gas_used` | refuse | `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 70 | `refuse_header_form_excess_blob_gas` | refuse | `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 71 | `refuse_header_form_access_list_hash` | refuse | `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 72 | `refuse_header_form_slot_number` | refuse | `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 73 | `refuse_header_form_no_registry_root` | refuse | `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 74 | `refuse_header_form_no_requests_hash` | refuse | `deferred_fields`, `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 75 | `refuse_header_form_no_withdrawals_root` | refuse | `header_form`, `rewards_root` | refuse/header_form | check | refuse/header_form | PASS |
| 76 | `refuse_header_form_legacy_extra` | refuse | `header_form` | refuse/header_form | check | refuse/header_form | PASS |
| 77 | `refuse_header_link_parent_hash` | refuse | `header_link` | refuse/header_link | check (retry) | refuse/header_link | PASS |
| 78 | `refuse_header_link_number` | refuse | `header_link` | refuse/header_link | check | refuse/header_link | PASS |
| 79 | `refuse_header_link_timestamp_same_slot` | refuse | `header_link` | refuse/header_link | check | refuse/header_link | PASS |
| 80 | `refuse_header_link_timestamp_off_grid` | refuse | `header_link` | refuse/header_link | check | refuse/header_link | PASS |
| 81 | `refuse_header_link_base_fee` | refuse | `header_link` | refuse/header_link | check | refuse/header_link | PASS |
| 82 | `refuse_payload_header` | refuse | `payload_header` | refuse/payload_header | payload | refuse/payload_header | PASS |
| 83 | `refuse_committee_evidence` | refuse | `committee_evidence` | refuse/committee_evidence | committee (emulated) | refuse/committee_evidence | PASS |
| 84 | `refuse_deferred_state_root` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse/deferred_fields | PASS |
| 85 | `refuse_deferred_receipts_root` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse/deferred_fields | PASS |
| 86 | `refuse_deferred_logs_bloom` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse/deferred_fields | PASS |
| 87 | `refuse_deferred_gas_used` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse/deferred_fields | PASS |
| 88 | `refuse_deferred_requests_hash` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse/deferred_fields | PASS |
| 89 | `refuse_tx_root_dropped_tx` | refuse | `tx_root` | refuse/tx_root | check | refuse/tx_root | PASS |
| 90 | `refuse_tx_root_added_tx` | refuse | `tx_root` | refuse/tx_root | check | refuse/tx_root | PASS |
| 91 | `refuse_tx_root_reordered` | refuse | `tx_root` | refuse/tx_root | check | refuse/tx_root | PASS |
| 92 | `refuse_tx_root_swapped_body` | refuse | `tx_root` | refuse/tx_root | check | refuse/tx_root | PASS |
| 93 | `refuse_rewards_root_header_only` | refuse | `rewards_root` | refuse/rewards_root | check | refuse/rewards_root | PASS |
| 94 | `refuse_rewards_body_amount` | refuse | `rewards_body` | refuse/rewards_body | check | refuse/rewards_root | PASS |
| 95 | `refuse_rewards_body_dropped` | refuse | `rewards_body` | refuse/rewards_body | check | refuse/rewards_root | PASS |
| 96 | `refuse_rewards_body_added` | refuse | `rewards_body` | refuse/rewards_body | check | refuse/rewards_root | PASS |
| 97 | `refuse_rewards_root_minted` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse/rewards_root | PASS |
| 98 | `refuse_rewards_root_order` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse/rewards_root | PASS |
| 99 | `refuse_rewards_root_none_paid` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse/rewards_root | PASS |
| 100 | `refuse_rewards_root_empty_trie_spelling` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse/rewards_root | PASS |
| 101 | `refuse_rewards_root_not_whole_gwei` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse/rewards_root | PASS |
| 102 | `refuse_rewards_root_over_u64_gwei` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse/rewards_root | PASS |
| 103 | `accept_more_transactions_than_gas_limit_over_21000` | accept | - | accept | - | accept | PASS |
| 104 | `refuse_body_verifiers` | refuse | `body_verifiers` | refuse/body_verifiers | decode | refuse/body_verifiers | PASS |
| 105 | `refuse_body_zkproof` | refuse | `body_zkproof` | refuse/body_zkproof | check | refuse/body_zkproof | PASS |
| 106 | `order_binding_before_envelope` | refuse | `chain_id`, `tx_root` | refuse/tx_root | check | refuse/tx_root | PASS |
| 107 | `order_header_before_body` | refuse | `header_link`, `tx_root` | refuse/header_link | check (retry) | refuse/header_link | PASS |
| 108 | `accept_high_s_authorization_of_a_sender` | accept | - | accept | - | accept | PASS |
| 109 | `accept_parity_2_authorization_of_a_sender` | accept | - | accept | - | accept | PASS |
| 110 | `accept_r_zero_authorization` | accept | - | accept | - | accept | PASS |
| 111 | `refuse_balance_value_overflow` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 112 | `refuse_balance_sum_overflow` | refuse | `balance` | refuse/balance | check | accept | PASS |
| 113 | `accept_balance_max_fee_u128_max` | accept | - | accept | - | accept | PASS |
| 114 | `refuse_balance_max_fee_u128_max` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 115 | `refuse_tx_decode_fee_wider_than_128_bits` | refuse | `tx_decode` | refuse/tx_decode | check | refuse/tx_decode | PASS |
| 116 | `refuse_tx_decode_fee_near_2_256_over_gas` | refuse | `tx_decode` | refuse/tx_decode | check | refuse/tx_decode | PASS |
| 117 | `gov5_shape1_credit_to_fresh_account` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 118 | `gov5_shape2_credit_from_underfunded_type4` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 119 | `gov5_shape3_credit_to_payee_delegated_in_block` | refuse | `authority_is_sender`, `balance` | refuse/authority_is_sender | check | refuse/balance | PASS |
| 120 | `gov5_shape4_authority_then_sender` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse/nonce | PASS |
| 121 | `gov5_shape4_self_sponsored` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse/nonce | PASS |
| 122 | `gov5_shape5_gas_between_intrinsic_and_floor` | refuse | `floor_gas` | refuse/floor_gas | check | refuse/floor_gas | PASS |
| 123 | `gov5_shape5_floor_over_cap` | refuse | `execution_gas_cap` | refuse/execution_gas_cap | check | refuse/execution_gas_cap | PASS |
| 124 | `order_envelope_before_transaction` | refuse | `chain_id`, `fee_cap_below_base_fee` | refuse/chain_id | check | refuse/fee_cap_below_base_fee | PASS |
| 125 | `order_transaction_lowest_index` | refuse | `fee_cap_below_base_fee`, `floor_gas`, `intrinsic_gas` | refuse/intrinsic_gas | check | refuse/intrinsic_gas | PASS |
| 126 | `order_within_transaction` | refuse | `fee_cap_below_base_fee`, `priority_fee_above_fee_cap` | refuse/priority_fee_above_fee_cap | check | refuse/priority_fee_above_fee_cap | PASS |
| 127 | `order_transaction_before_block_gas` | refuse | `block_gas`, `priority_fee_above_fee_cap` | refuse/block_gas | check | refuse/priority_fee_above_fee_cap | PASS |
| 128 | `order_block_gas_before_state` | refuse | `block_gas`, `nonce` | refuse/block_gas | check | refuse/nonce | PASS |
| 129 | `order_authority_before_state` | refuse | `authority_is_sender`, `nonce` | refuse/authority_is_sender | check | refuse/nonce | PASS |
| 130 | `order_code_before_nonce` | refuse | `nonce`, `sender_code` | refuse/sender_code | check | refuse/nonce | PASS |
| 131 | `order_state_before_balance` | refuse | `balance`, `nonce` | refuse/balance | check | refuse/balance | PASS |

# P1 includability vectors, round 3.1: gov5 results

Vectors: n42-rs main `b24284521`, `crates/n42/engine-types/testdata/p1_includability_vectors.json`
(schema `n42-p1-includability-vectors-3`, 169 vectors, 36 accept / 133 refuse, sha256
`d2e54aa6564db85e8fc3f8e2c0d8361f85072eb988945577c25425df09ce7eac`), copied byte-exact to
`internal/testdata/profile1/p1_includability_vectors_r3.json`. It replaces the round-3 file of `fb9b7d70e`
(163 vectors, sha256 `2f65c5ec...d712`, on which gov5 passed 163/163). Rule: rs `docs/P1_INCLUDABILITY_DRAFT.md`. Harness: `TestP1IncludabilityVectorsR3` (`internal/consensus/hotstuff/profile1_includability_r2_test.go`),
the round-2 harness described in `docs/P1_INCLUDABILITY_R2_RESULTS.md` with the schema-3 body.

## Summary

gov5 base: `test/p1-includability-vectors` 03fee42d (fix/p1-includability-final-rule a3e8882a), branch
`test/p1-includability-vectors-r3`.

| Round | PASS | FAIL |
|---|---|---|
| r3.1 (169) | **169** | 0 |
| r3 (163, `fb9b7d70e`, before this update) | 163 | 0 |
| r2 (131, same harness) | 131 | 0 |
| r1 (74, `TestP1IncludabilityVectors`) | 74 | 0 |

Every accept vector imports; no vector passes the vote check and fails the import. gov5's encoding of every block
is exactly the vector's `blockBytes`.

## Import verdict (consensus-critical, coordinator ruling)

The import column is gov5's node import, in the order the node runs it (final-rule `a3e8882a`):

1. header rules: `HotStuff.VerifyHeaders` from `insertChain` (`internal/blockchain.go:2212`), with the seal skipped
   and the committee link emulated as for the vote;
2. body: `BlockValidator.ValidateBody` from the insert iterator (`internal/blockchain_insert.go:104`;
   `internal/block_validator.go:61-101`);
3. deferred fields: `executeImportBlock` (`internal/blockchain.go:2745-2768`) re-reads the parent header and runs
   `checkDeferredHeader` (`internal/deferred_execution.go:60-101`) against the parent's stored `ExecutedResult`; a
   mismatch is `consensus.ErrExecutionInvalid`. `checkDeferredHeader` is unexported, so the harness repeats its
   comparisons (state root, receipts root, bloom, gas used, requests hash) over the exported
   `ExecutedResultOfHeader` (`p1R2DeferredFields`);
4. `StateProcessor.Process` (`internal/blockchain.go:2777`, `:2780`): execution, Finalize's rewards and
   `checkProfile1Rewards`.

`InsertChain` itself is not driven: it needs the QMDB tree at the parent (`ensureQMDBTreeAtParent`) and
`ValidateState`'s post-state root, which the vectors do not carry. Import ids: the stage-H and binding refusals use
the vote mapping; executor errors map by sentinel (`ErrInvalidSig` -> `signature`, `ErrNonceTooLow`/`High` ->
`nonce`, `ErrNonceMax` -> `nonce_max`, `ErrInsufficientFunds` -> `balance`, `ErrSenderNoEOA` -> `sender_code`,
`ErrFloorDataGas` -> `floor_gas`, or `execution_gas_cap` for "intrinsic cost", `ErrGasLimitTooHigh` -> `block_gas`).
An executor id is the executor's view at the failing transaction and need not be in the vector's set: the four
authority vectors whose import fails report `nonce` (the authorization bumped the nonce), and the three
`refuse_rewards_body_*` report `rewards_root` (`checkProfile1Rewards` compares the root of the body's list, so it
cannot tell the side).

With the deferred check in place the five `refuse_deferred_*` vectors refuse at import. **Refused at the vote,
accepted at import: 11** (pinned in the test):

- `refuse_legacy_without_chain_id` (vote: `chain_id`)
- `refuse_block_gas_over_by_one` (vote: `block_gas`)
- `refuse_three_170m_transfers` (vote: `block_gas`)
- `refuse_sender_then_authority` (vote: `authority_is_sender`)
- `refuse_sender_then_authority_next_nonce` (vote: `authority_is_sender`)
- `refuse_self_sponsored_authorization_alone` (vote: `authority_is_sender`)
- `refuse_delegated_sender` (vote: `sender_code`)
- `refuse_delegated_sender_second` (vote: `sender_code`)
- `refuse_balance_two_transactions_one_wei_short` (vote: `balance`)
- `refuse_fund_then_spend_partial` (vote: `balance`)
- `refuse_balance_sum_overflow` (vote: `balance`)

Machine-readable: `docs/P1_INCLUDABILITY_R3_RESULTS.json` (schema `gov5-p1-includability-results-1`, 169 entries;
per vector: `name`, `expected`, `expectedSet`, `gov5Vote` and `gov5Import` as `{result, check, stage, error}`, `pass`).

## Schema 3 in the harness

- `body.zkproof`: null = absent; otherwise written as the fifth element, so `"0x"` is a present empty element
  (0x80). `refuse_body_zkproof_explicit_empty` is refused as `body_zkproof` (`internal.ErrProfile1BodyZkProof`) at
  vote and import.
- `body.verifiers`: each entry is written as the raw RLP item given. `refuse_body_verifiers` (a 48-byte string,
  not a gov5 `Verify`) fails gov5's decode and maps to `body_verifiers` (the set also holds `tx_decode`);
  `refuse_body_verifiers_well_formed` decodes and is refused by the binding stage
  (`internal.ErrProfile1BodyVerifiers`).
- `body.transactionTemplate` (`accept_more_transactions_than_gas_limit_over_21000`, 22,858 transactions): expanded
  with gov5's signer (`transaction.SignTx`, libsecp256k1's RFC 6979 nonces, low s), one EIP-1559 transaction per
  nonce `nonceStart + i` from `keys[from]`. The expansion matches `first` and `last` byte for byte, the block is
  exactly `blockBytes` (2,628,862), and its hash is `votedBlockHash`, so the header's `transactionsRoot` binds it.
  gov5 accepts it at vote and import. The whole r2+r3 run peaks at ~0.6 GB RSS (the `go test` process tree).

## Width pairs (section 3.2, "Integer widths")

All `width_*` vectors pass. The `_over` byte-width and 64-bit fields (nonce, gas, value 33 bytes, access-list
address/key, authorization chain id/nonce/yParity/r/s/address) fail gov5's wire decode (`tx_decode`). The 128-bit
fee fields over the bound (`width_tip_over`, `width_fee_over`, `width_gas_price_over`) decode and are refused by
`internal.ErrProfile1FeeWidth` (-> `tx_decode`). F10 (id-only) as ruled: `width_chain_id_over` and
`width_legacy_v_chain_id_over` are refused as `chain_id`, `width_blob_fee_over` as `tx_type`, and
`refuse_signature_y_parity_2` as `signature`; each id is in its vector's set.

## Failures

None on the vote side; no new vote id mapping was needed for round 3 / 3.1.

## Re-running with a later round

```bash
GOTOOLCHAIN=local TMPDIR=/data/blockchain/gov5-work/tmp/inclr2 GOTMPDIR=/data/blockchain/gov5-work/tmp/inclr2 \
N42_P1_INCL_VECTORS=/abs/path/vectors_r4.json N42_P1_INCL_VECTORS_SHA256=<published sha256> \
N42_P1_INCL_RESULTS_MD=/abs/path/results.md N42_P1_INCL_RESULTS_JSON=/abs/path/results.json \
go test -count=1 -tags nosqlite,noboltdb ./internal/consensus/hotstuff/ -run TestP1IncludabilityVectorsR3 -v
```

The overrides apply to the newest round's test (R3); R2 keeps its pinned file.

## Per-vector table

The "gov5 vote" and "gov5 import" columns are outcome/id.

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
| 104 | `refuse_body_verifiers` | refuse | `body_verifiers`, `tx_decode` | refuse/body_verifiers | decode | refuse/body_verifiers | PASS |
| 105 | `refuse_body_verifiers_well_formed` | refuse | `body_verifiers` | refuse/body_verifiers | check | refuse/body_verifiers | PASS |
| 106 | `refuse_body_zkproof` | refuse | `body_zkproof` | refuse/body_zkproof | check | refuse/body_zkproof | PASS |
| 107 | `refuse_body_zkproof_explicit_empty` | refuse | `body_zkproof` | refuse/body_zkproof | check | refuse/body_zkproof | PASS |
| 108 | `order_binding_before_envelope` | refuse | `chain_id`, `tx_root` | refuse/tx_root | check | refuse/tx_root | PASS |
| 109 | `order_header_before_body` | refuse | `header_link`, `tx_root` | refuse/header_link | check (retry) | refuse/header_link | PASS |
| 110 | `accept_high_s_authorization_of_a_sender` | accept | - | accept | - | accept | PASS |
| 111 | `accept_parity_2_authorization_of_a_sender` | accept | - | accept | - | accept | PASS |
| 112 | `accept_r_zero_authorization` | accept | - | accept | - | accept | PASS |
| 113 | `refuse_balance_value_overflow` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 114 | `refuse_balance_sum_overflow` | refuse | `balance` | refuse/balance | check | accept | PASS |
| 115 | `accept_balance_max_fee_u128_max` | accept | - | accept | - | accept | PASS |
| 116 | `refuse_balance_max_fee_u128_max` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 117 | `refuse_tx_decode_fee_wider_than_128_bits` | refuse | `tx_decode` | refuse/tx_decode | check | refuse/tx_decode | PASS |
| 118 | `refuse_tx_decode_fee_near_2_256_over_gas` | refuse | `tx_decode` | refuse/tx_decode | check | refuse/tx_decode | PASS |
| 119 | `width_nonce_max` | refuse | `nonce`, `nonce_max` | refuse/nonce | check | refuse/nonce | PASS |
| 120 | `width_nonce_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 121 | `width_gas_max` | refuse | `balance`, `block_gas` | refuse/block_gas | check | refuse/block_gas | PASS |
| 122 | `width_gas_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 123 | `width_chain_id_max` | refuse | `chain_id` | refuse/chain_id | check | refuse/chain_id | PASS |
| 124 | `width_chain_id_over` | refuse | `chain_id`, `signature`, `tx_decode` | refuse/chain_id | check | refuse/chain_id | PASS |
| 125 | `width_value_max` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 126 | `width_value_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 127 | `width_tip_max` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 128 | `width_tip_over` | refuse | `tx_decode` | refuse/tx_decode | check | refuse/tx_decode | PASS |
| 129 | `width_fee_max` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 130 | `width_fee_over` | refuse | `tx_decode` | refuse/tx_decode | check | refuse/tx_decode | PASS |
| 131 | `width_gas_price_max` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 132 | `width_gas_price_over` | refuse | `tx_decode` | refuse/tx_decode | check | refuse/tx_decode | PASS |
| 133 | `width_tx_r_max` | refuse | `signature` | refuse/signature | check | refuse/signature | PASS |
| 134 | `width_tx_r_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 135 | `width_tx_s_max` | refuse | `signature` | refuse/signature | check | refuse/signature | PASS |
| 136 | `width_tx_s_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 137 | `width_legacy_v_chain_id_max` | refuse | `chain_id` | refuse/chain_id | check | refuse/chain_id | PASS |
| 138 | `width_blob_fee_max` | refuse | `tx_type` | refuse/tx_type | check | refuse/tx_type | PASS |
| 139 | `width_legacy_v_chain_id_over` | refuse | `chain_id`, `signature`, `tx_decode` | refuse/chain_id | check | refuse/chain_id | PASS |
| 140 | `width_blob_fee_over` | refuse | `tx_decode`, `tx_type` | refuse/tx_type | check | refuse/tx_type | PASS |
| 141 | `width_access_list_exact` | accept | - | accept | - | accept | PASS |
| 142 | `width_access_list_address_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 143 | `width_access_list_key_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 144 | `width_auth_chain_id_max` | accept | - | accept | - | accept | PASS |
| 145 | `width_auth_chain_id_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 146 | `width_auth_nonce_max` | accept | - | accept | - | accept | PASS |
| 147 | `width_auth_nonce_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 148 | `width_auth_y_parity_max` | accept | - | accept | - | accept | PASS |
| 149 | `width_auth_y_parity_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 150 | `width_auth_r_max` | accept | - | accept | - | accept | PASS |
| 151 | `width_auth_r_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 152 | `width_auth_s_max` | accept | - | accept | - | accept | PASS |
| 153 | `width_auth_s_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 154 | `width_auth_address_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse/tx_decode | PASS |
| 155 | `gov5_shape1_credit_to_fresh_account` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 156 | `gov5_shape2_credit_from_underfunded_type4` | refuse | `balance` | refuse/balance | check | refuse/balance | PASS |
| 157 | `gov5_shape3_credit_to_payee_delegated_in_block` | refuse | `authority_is_sender`, `balance` | refuse/authority_is_sender | check | refuse/balance | PASS |
| 158 | `gov5_shape4_authority_then_sender` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse/nonce | PASS |
| 159 | `gov5_shape4_self_sponsored` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse/nonce | PASS |
| 160 | `gov5_shape5_gas_between_intrinsic_and_floor` | refuse | `floor_gas` | refuse/floor_gas | check | refuse/floor_gas | PASS |
| 161 | `gov5_shape5_floor_over_cap` | refuse | `execution_gas_cap` | refuse/execution_gas_cap | check | refuse/execution_gas_cap | PASS |
| 162 | `order_envelope_before_transaction` | refuse | `chain_id`, `fee_cap_below_base_fee` | refuse/chain_id | check | refuse/fee_cap_below_base_fee | PASS |
| 163 | `order_transaction_lowest_index` | refuse | `fee_cap_below_base_fee`, `floor_gas`, `intrinsic_gas` | refuse/intrinsic_gas | check | refuse/intrinsic_gas | PASS |
| 164 | `order_within_transaction` | refuse | `fee_cap_below_base_fee`, `priority_fee_above_fee_cap` | refuse/priority_fee_above_fee_cap | check | refuse/priority_fee_above_fee_cap | PASS |
| 165 | `order_transaction_before_block_gas` | refuse | `block_gas`, `priority_fee_above_fee_cap` | refuse/block_gas | check | refuse/priority_fee_above_fee_cap | PASS |
| 166 | `order_block_gas_before_state` | refuse | `block_gas`, `nonce` | refuse/block_gas | check | refuse/nonce | PASS |
| 167 | `order_authority_before_state` | refuse | `authority_is_sender`, `nonce` | refuse/authority_is_sender | check | refuse/nonce | PASS |
| 168 | `order_code_before_nonce` | refuse | `nonce`, `sender_code` | refuse/sender_code | check | refuse/nonce | PASS |
| 169 | `order_state_before_balance` | refuse | `balance`, `nonce` | refuse/balance | check | refuse/balance | PASS |

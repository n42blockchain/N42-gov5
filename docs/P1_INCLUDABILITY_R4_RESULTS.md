# P1 includability vectors, round 4: gov5 results

Vectors: n42-rs main `eb88389d2`, `crates/n42/engine-types/testdata/p1_includability_vectors.json`
(schema `n42-p1-includability-vectors-4`, 171 vectors: 36 accept / 133 refuse / 2 open, sha256
`e8f60b12b54a06c5e65dbfb99de5b2ec95b4d6a31a9948c48a9f6ed4c9e972fa`), copied byte-exact to
`internal/testdata/profile1/p1_includability_vectors_r4.json`. Rule: rs `docs/P1_INCLUDABILITY_DRAFT.md` at
`eb88389d2`. Harness: `TestP1IncludabilityVectorsR4` (`internal/consensus/hotstuff/profile1_includability_r2_test.go`),
the round-3.1 harness (`docs/P1_INCLUDABILITY_R3_RESULTS.md`, same vote and import paths) extended to schema 4.
gov5 base: origin/main `d3437b4c` merged into `test/p1-includability-vectors-r3`.

## Summary

| Round | Vote PASS | Import outcome matches `import.result` | Open |
|---|---|---|---|
| r4 (171) | **169 / 169** | **169 / 169** | 2 (reported below) |
| r3.1 (169) | 169 / 169 | - | - |
| r2 (131) | 131 / 131 | - | - |

Schema 4 adds `import.result` (accept / refuse, or open) per vector. Per the ruling only the outcome binds at
import, not the id; the test fails on any mismatch. The 11 vectors gov5 refuses at the vote and imports are the
same 11 as r3.1 (pinned), and the vectors expect `import: accept` for each of them.

## Harness changes for schema 4

- `import.result` is read and compared with gov5's import verdict for every non-open vector.
- An `open` vector (`expected.result` and `import.result` both `open`) is run on both paths and reported,
  not asserted. A panic in the import is caught and reported as a refusal at stage `panic`.
- The parent state is now the standard genesis's whole allocation (the four system contracts and the dev faucet
  `0x42e9...586e`) overlaid with the vector's `parentState`, as rs's `parent_alloc` does
  (`crates/n42/engine-types/src/p1_open_vectors.rs`). Before this change it held only the four system contracts.
  r2 and r3.1 still pass in full.

## Open vectors (draft 9.7, balance credits past 2^256 - 1)

Root definition: the draft and `p1_open_vectors.rs` use `qmdb_genesis_root`, a fresh QMDB forest over the whole
state (rs `crates/chainspec/src/qmdb.rs:368`). It is not the incremental root a live chain carries. gov5's
equivalent is `internal.QMDBGenesisRoot` (`internal/genesis_qmdb.go:101`), the QMDB root computer over the plain
state. The harness commits the block's writes to the plain state with `CommitBlock` after `Process`, as
`internal/blockchain_write.go:383` does, then computes that root. It also computes the root with the credited
balance set to the saturated value and to the wrapped value, for comparison. The vectors'
`parent.executed.stateRoot` (`0x67305738...794a`, the same in both vectors) is a label, not this root. The
fresh-forest parent roots are `0xa99b36a5...867d` (transfer) and `0x72685c73...8f6f` (reward).

| Vector | gov5 vote | gov5 import | Credited balance before -> after | gov5 post-state root | rs (saturates) |
|---|---|---|---|---|---|
| `open_transfer_to_max_balance` | accept | accept | `0xb27b...6e52e`: 2^256 - 1 -> **0** (wraps) | `0x0ab2c4afd0ea9fdf81a1c6ca33f3d7fb29caadce3681a1decd1c460e1b89a905` | `0xa41e7cb6d488de49532860192ed1d2b1591a8ce7155c3b10eac871ade592f3d7` |
| `open_reward_to_max_balance` | accept | accept | coinbase `0x12DF...d1D6`: 2^256 - 1 -> **999999999999999999** = 1 ETH - 1 wei (wraps) | `0x40a319ec1961474d1a7dd06c23736e19a326ea8886cd10cfbbaa66b356774833` | `0xee358ccc911bd456207300929bb105d5bbfe9d528bf12121e45820255d10cc4f` |

- **Outcome:** both vectors are accepted at the vote and at import, the same as rs (`Ok`). Nothing refuses and nothing panics.
- **Balance:** gov5 wraps. For the transfer, the EVM value transfer calls `stateObject.AddBalance`, which is
  `uint256.Add` with no overflow check (`modules/state/state_object.go:570-572`). For the reward, the hotstuff
  `Finalize` dev block reward calls `ibs.AddBalance(header.Coinbase, amount)`
  (`internal/consensus/hotstuff/adapter.go:818-819`, the `DevBlockReward` branch). The credit goes through
  `IntraBlockState.AddBalance`, whose not-yet-loaded path adds to `balanceInc` (`modules/state/intra_block_state.go:979`)
  and later applies it with `Balance.Add` (`:1118`). Both of those adds wrap too.
- **Root:** gov5's post-state roots equal the wrapped roots that rs's draft gives (`0x0ab2c4af...a905` and
  `0x40a319ec...4833`). The root gov5 computes with the credited balance saturated equals rs's root for both vectors
  (`0xa41e7cb6...f3d7` and `0xee358ccc...0cc4f`). The two clients therefore build the same forest from the same
  state. The only difference is the arithmetic, and on these blocks gov5 (wrap) and rs/evm2 (saturate) would split
  on the post-state root.

## Re-running

```
go test -count=1 -tags nosqlite,noboltdb ./internal/consensus/hotstuff/ -run TestP1IncludabilityVectorsR4 -v
```

`N42_P1_INCL_VECTORS` / `N42_P1_INCL_VECTORS_SHA256` point the R4 test at a later file.
`N42_P1_INCL_RESULTS_MD` / `N42_P1_INCL_RESULTS_JSON` write the table below and
`docs/P1_INCLUDABILITY_R4_RESULTS.json` (schema `gov5-p1-includability-results-2`, which adds `expectedImport`,
`importMatch` and the open reports).

## Per-vector table

Vectors: `p1_includability_vectors_r4.json` (`n42-p1-includability-vectors-4`, sha256 `e8f60b12b54a06c5e65dbfb99de5b2ec95b4d6a31a9948c48a9f6ed4c9e972fa`), 171 vectors: **169 PASS**, 0 slot-5 (expected), 0 other FAIL.

Import outcome (`import.result`, accept / refuse, no id) matches gov5's import: **169 of 169**.

| # | Vector | Expected | Expected set | gov5 vote | gov5 stage | Expected import | gov5 import | Result |
|---|---|---|---|---|---|---|---|---|
| 1 | `accept_empty_block` | accept | - | accept | - | accept | accept | PASS |
| 2 | `accept_one_transfer` | accept | - | accept | - | accept | accept | PASS |
| 3 | `accept_legacy_eip155` | accept | - | accept | - | accept | accept | PASS |
| 4 | `refuse_tx_decode` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 5 | `refuse_tx_type_blob` | refuse | `tx_type` | refuse/tx_type | check | refuse | refuse/tx_type | PASS |
| 6 | `refuse_tx_type_altsig` | refuse | `chain_id`, `tx_decode`, `tx_type` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 7 | `refuse_signature_y_parity_2` | refuse | `signature`, `tx_decode` | refuse/signature | check | refuse | refuse/signature | PASS |
| 8 | `refuse_tx_unknown_type_byte` | refuse | `tx_decode`, `tx_type` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 9 | `refuse_chain_id` | refuse | `chain_id` | refuse/chain_id | check | refuse | refuse/chain_id | PASS |
| 10 | `refuse_legacy_without_chain_id` | refuse | `chain_id` | refuse/chain_id | check | accept | accept | PASS |
| 11 | `refuse_signature_high_s` | refuse | `signature` | refuse/signature | check | refuse | refuse/signature | PASS |
| 12 | `accept_priority_fee_equal_fee_cap` | accept | - | accept | - | accept | accept | PASS |
| 13 | `refuse_priority_fee_above_fee_cap` | refuse | `priority_fee_above_fee_cap` | refuse/priority_fee_above_fee_cap | check | refuse | refuse/priority_fee_above_fee_cap | PASS |
| 14 | `accept_fee_cap_equal_base_fee` | accept | - | accept | - | accept | accept | PASS |
| 15 | `refuse_fee_cap_below_base_fee` | refuse | `fee_cap_below_base_fee` | refuse/fee_cap_below_base_fee | check | refuse | refuse/fee_cap_below_base_fee | PASS |
| 16 | `refuse_empty_authorization_list` | refuse | `empty_authorization_list` | refuse/empty_authorization_list | check | refuse | refuse/empty_authorization_list | PASS |
| 17 | `accept_initcode_at_cap` | accept | - | accept | - | accept | accept | PASS |
| 18 | `refuse_initcode_over_cap` | refuse | `initcode_size` | refuse/initcode_size | check | refuse | refuse/initcode_size | PASS |
| 19 | `refuse_nonce_max` | refuse | `nonce_max` | refuse/nonce_max | check | refuse | refuse/nonce_max | PASS |
| 20 | `accept_intrinsic_transfer_exact` | accept | - | accept | - | accept | accept | PASS |
| 21 | `refuse_intrinsic_transfer_short` | refuse | `floor_gas`, `intrinsic_gas` | refuse/intrinsic_gas | check | refuse | refuse/intrinsic_gas | PASS |
| 22 | `accept_intrinsic_self_transfer_exact` | accept | - | accept | - | accept | accept | PASS |
| 23 | `refuse_intrinsic_self_transfer_short` | refuse | `floor_gas`, `intrinsic_gas` | refuse/intrinsic_gas | check | refuse | refuse/intrinsic_gas | PASS |
| 24 | `accept_floor_gas_exact` | accept | - | accept | - | accept | accept | PASS |
| 25 | `refuse_floor_gas_short` | refuse | `floor_gas` | refuse/floor_gas | check | refuse | refuse/floor_gas | PASS |
| 26 | `accept_intrinsic_access_list_exact` | accept | - | accept | - | accept | accept | PASS |
| 27 | `refuse_intrinsic_access_list_short` | refuse | `intrinsic_gas` | refuse/intrinsic_gas | check | refuse | refuse/intrinsic_gas | PASS |
| 28 | `accept_intrinsic_authorization_exact` | accept | - | accept | - | accept | accept | PASS |
| 29 | `refuse_intrinsic_authorization_short` | refuse | `intrinsic_gas` | refuse/intrinsic_gas | check | refuse | refuse/intrinsic_gas | PASS |
| 30 | `accept_execution_gas_at_cap` | accept | - | accept | - | accept | accept | PASS |
| 31 | `refuse_execution_gas_over_cap` | refuse | `execution_gas_cap` | refuse/execution_gas_cap | check | refuse | refuse/execution_gas_cap | PASS |
| 32 | `accept_block_gas_at_limit` | accept | - | accept | - | accept | accept | PASS |
| 33 | `refuse_block_gas_over_by_one` | refuse | `block_gas` | refuse/block_gas | check | accept | accept | PASS |
| 34 | `refuse_three_170m_transfers` | refuse | `block_gas` | refuse/block_gas | check | accept | accept | PASS |
| 35 | `accept_two_170m_one_140m` | accept | - | accept | - | accept | accept | PASS |
| 36 | `accept_relayed_authorization` | accept | - | accept | - | accept | accept | PASS |
| 37 | `refuse_authority_then_sender` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse | refuse/nonce | PASS |
| 38 | `refuse_sender_then_authority` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | accept | accept | PASS |
| 39 | `refuse_sender_then_authority_next_nonce` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | accept | accept | PASS |
| 40 | `refuse_self_sponsored_authorization` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse | refuse/nonce | PASS |
| 41 | `refuse_self_sponsored_authorization_alone` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | accept | accept | PASS |
| 42 | `accept_unrecoverable_authorization_ignored` | accept | - | accept | - | accept | accept | PASS |
| 43 | `refuse_sender_with_code` | refuse | `sender_code` | refuse/sender_code | check | refuse | refuse/sender_code | PASS |
| 44 | `refuse_delegated_sender` | refuse | `sender_code` | refuse/sender_code | check | accept | accept | PASS |
| 45 | `refuse_delegated_sender_second` | refuse | `sender_code` | refuse/sender_code | check | accept | accept | PASS |
| 46 | `accept_nonces_contiguous` | accept | - | accept | - | accept | accept | PASS |
| 47 | `accept_nonces_interleaved` | accept | - | accept | - | accept | accept | PASS |
| 48 | `refuse_nonce_gap_first` | refuse | `nonce` | refuse/nonce | check | refuse | refuse/nonce | PASS |
| 49 | `refuse_nonce_too_low` | refuse | `nonce` | refuse/nonce | check | refuse | refuse/nonce | PASS |
| 50 | `refuse_nonce_duplicate` | refuse | `nonce` | refuse/nonce | check | refuse | refuse/nonce | PASS |
| 51 | `refuse_nonce_gap_later` | refuse | `nonce` | refuse/nonce | check | refuse | refuse/nonce | PASS |
| 52 | `refuse_nonce_unknown_sender` | refuse | `balance`, `nonce` | refuse/nonce | check | refuse | refuse/nonce | PASS |
| 53 | `accept_balance_exact` | accept | - | accept | - | accept | accept | PASS |
| 54 | `refuse_balance_one_wei_short` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 55 | `accept_balance_two_transactions_exact` | accept | - | accept | - | accept | accept | PASS |
| 56 | `refuse_balance_two_transactions_one_wei_short` | refuse | `balance` | refuse/balance | check | accept | accept | PASS |
| 57 | `accept_balance_worst_case_at_fee_cap` | accept | - | accept | - | accept | accept | PASS |
| 58 | `refuse_balance_worst_case_at_fee_cap` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 59 | `refuse_fund_then_spend` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 60 | `refuse_fund_then_spend_partial` | refuse | `balance` | refuse/balance | check | accept | accept | PASS |
| 61 | `accept_spend_then_receive` | accept | - | accept | - | accept | accept | PASS |
| 62 | `accept_binding_consistent` | accept | - | accept | - | accept | accept | PASS |
| 63 | `accept_binding_empty_block` | accept | - | accept | - | accept | accept | PASS |
| 64 | `accept_block_size_at_cap` | accept | - | accept | - | accept | accept | PASS |
| 65 | `refuse_block_size_one_over` | refuse | `block_size` | refuse/block_size | stream | refuse | refuse/block_size | PASS |
| 66 | `refuse_header_form_ommers_hash_empty_list` | refuse | `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 67 | `refuse_header_form_difficulty` | refuse | `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 68 | `refuse_header_form_gas_limit` | refuse | `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 69 | `refuse_header_form_blob_gas_used` | refuse | `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 70 | `refuse_header_form_excess_blob_gas` | refuse | `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 71 | `refuse_header_form_access_list_hash` | refuse | `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 72 | `refuse_header_form_slot_number` | refuse | `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 73 | `refuse_header_form_no_registry_root` | refuse | `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 74 | `refuse_header_form_no_requests_hash` | refuse | `deferred_fields`, `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 75 | `refuse_header_form_no_withdrawals_root` | refuse | `header_form`, `rewards_root` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 76 | `refuse_header_form_legacy_extra` | refuse | `header_form` | refuse/header_form | check | refuse | refuse/header_form | PASS |
| 77 | `refuse_header_link_parent_hash` | refuse | `header_link` | refuse/header_link | check (retry) | refuse | refuse/header_link | PASS |
| 78 | `refuse_header_link_number` | refuse | `header_link` | refuse/header_link | check | refuse | refuse/header_link | PASS |
| 79 | `refuse_header_link_timestamp_same_slot` | refuse | `header_link` | refuse/header_link | check | refuse | refuse/header_link | PASS |
| 80 | `refuse_header_link_timestamp_off_grid` | refuse | `header_link` | refuse/header_link | check | refuse | refuse/header_link | PASS |
| 81 | `refuse_header_link_base_fee` | refuse | `header_link` | refuse/header_link | check | refuse | refuse/header_link | PASS |
| 82 | `refuse_payload_header` | refuse | `payload_header` | refuse/payload_header | payload | refuse | refuse/payload_header | PASS |
| 83 | `refuse_committee_evidence` | refuse | `committee_evidence` | refuse/committee_evidence | committee (emulated) | refuse | refuse/committee_evidence | PASS |
| 84 | `refuse_deferred_state_root` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse | refuse/deferred_fields | PASS |
| 85 | `refuse_deferred_receipts_root` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse | refuse/deferred_fields | PASS |
| 86 | `refuse_deferred_logs_bloom` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse | refuse/deferred_fields | PASS |
| 87 | `refuse_deferred_gas_used` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse | refuse/deferred_fields | PASS |
| 88 | `refuse_deferred_requests_hash` | refuse | `deferred_fields` | refuse/deferred_fields | check | refuse | refuse/deferred_fields | PASS |
| 89 | `refuse_tx_root_dropped_tx` | refuse | `tx_root` | refuse/tx_root | check | refuse | refuse/tx_root | PASS |
| 90 | `refuse_tx_root_added_tx` | refuse | `tx_root` | refuse/tx_root | check | refuse | refuse/tx_root | PASS |
| 91 | `refuse_tx_root_reordered` | refuse | `tx_root` | refuse/tx_root | check | refuse | refuse/tx_root | PASS |
| 92 | `refuse_tx_root_swapped_body` | refuse | `tx_root` | refuse/tx_root | check | refuse | refuse/tx_root | PASS |
| 93 | `refuse_rewards_root_header_only` | refuse | `rewards_root` | refuse/rewards_root | check | refuse | refuse/rewards_root | PASS |
| 94 | `refuse_rewards_body_amount` | refuse | `rewards_body` | refuse/rewards_body | check | refuse | refuse/rewards_root | PASS |
| 95 | `refuse_rewards_body_dropped` | refuse | `rewards_body` | refuse/rewards_body | check | refuse | refuse/rewards_root | PASS |
| 96 | `refuse_rewards_body_added` | refuse | `rewards_body` | refuse/rewards_body | check | refuse | refuse/rewards_root | PASS |
| 97 | `refuse_rewards_root_minted` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse | refuse/rewards_root | PASS |
| 98 | `refuse_rewards_root_order` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse | refuse/rewards_root | PASS |
| 99 | `refuse_rewards_root_none_paid` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse | refuse/rewards_root | PASS |
| 100 | `refuse_rewards_root_empty_trie_spelling` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse | refuse/rewards_root | PASS |
| 101 | `refuse_rewards_root_not_whole_gwei` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse | refuse/rewards_root | PASS |
| 102 | `refuse_rewards_root_over_u64_gwei` | refuse | `rewards_body`, `rewards_root` | refuse/rewards_root | check | refuse | refuse/rewards_root | PASS |
| 103 | `accept_more_transactions_than_gas_limit_over_21000` | accept | - | accept | - | accept | accept | PASS |
| 104 | `refuse_body_verifiers` | refuse | `body_verifiers`, `tx_decode` | refuse/body_verifiers | decode | refuse | refuse/body_verifiers | PASS |
| 105 | `refuse_body_verifiers_well_formed` | refuse | `body_verifiers` | refuse/body_verifiers | check | refuse | refuse/body_verifiers | PASS |
| 106 | `refuse_body_zkproof` | refuse | `body_zkproof` | refuse/body_zkproof | check | refuse | refuse/body_zkproof | PASS |
| 107 | `refuse_body_zkproof_explicit_empty` | refuse | `body_zkproof` | refuse/body_zkproof | check | refuse | refuse/body_zkproof | PASS |
| 108 | `order_binding_before_envelope` | refuse | `chain_id`, `tx_root` | refuse/tx_root | check | refuse | refuse/tx_root | PASS |
| 109 | `order_header_before_body` | refuse | `header_link`, `tx_root` | refuse/header_link | check (retry) | refuse | refuse/header_link | PASS |
| 110 | `accept_high_s_authorization_of_a_sender` | accept | - | accept | - | accept | accept | PASS |
| 111 | `accept_parity_2_authorization_of_a_sender` | accept | - | accept | - | accept | accept | PASS |
| 112 | `accept_r_zero_authorization` | accept | - | accept | - | accept | accept | PASS |
| 113 | `refuse_balance_value_overflow` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 114 | `refuse_balance_sum_overflow` | refuse | `balance` | refuse/balance | check | accept | accept | PASS |
| 115 | `accept_balance_max_fee_u128_max` | accept | - | accept | - | accept | accept | PASS |
| 116 | `refuse_balance_max_fee_u128_max` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 117 | `refuse_tx_decode_fee_wider_than_128_bits` | refuse | `tx_decode` | refuse/tx_decode | check | refuse | refuse/tx_decode | PASS |
| 118 | `refuse_tx_decode_fee_near_2_256_over_gas` | refuse | `tx_decode` | refuse/tx_decode | check | refuse | refuse/tx_decode | PASS |
| 119 | `width_nonce_max` | refuse | `nonce`, `nonce_max` | refuse/nonce | check | refuse | refuse/nonce | PASS |
| 120 | `width_nonce_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 121 | `width_gas_max` | refuse | `balance`, `block_gas` | refuse/block_gas | check | refuse | refuse/block_gas | PASS |
| 122 | `width_gas_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 123 | `width_chain_id_max` | refuse | `chain_id` | refuse/chain_id | check | refuse | refuse/chain_id | PASS |
| 124 | `width_chain_id_over` | refuse | `chain_id`, `signature`, `tx_decode` | refuse/chain_id | check | refuse | refuse/chain_id | PASS |
| 125 | `width_value_max` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 126 | `width_value_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 127 | `width_tip_max` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 128 | `width_tip_over` | refuse | `tx_decode` | refuse/tx_decode | check | refuse | refuse/tx_decode | PASS |
| 129 | `width_fee_max` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 130 | `width_fee_over` | refuse | `tx_decode` | refuse/tx_decode | check | refuse | refuse/tx_decode | PASS |
| 131 | `width_gas_price_max` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 132 | `width_gas_price_over` | refuse | `tx_decode` | refuse/tx_decode | check | refuse | refuse/tx_decode | PASS |
| 133 | `width_tx_r_max` | refuse | `signature` | refuse/signature | check | refuse | refuse/signature | PASS |
| 134 | `width_tx_r_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 135 | `width_tx_s_max` | refuse | `signature` | refuse/signature | check | refuse | refuse/signature | PASS |
| 136 | `width_tx_s_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 137 | `width_legacy_v_chain_id_max` | refuse | `chain_id` | refuse/chain_id | check | refuse | refuse/chain_id | PASS |
| 138 | `width_blob_fee_max` | refuse | `tx_type` | refuse/tx_type | check | refuse | refuse/tx_type | PASS |
| 139 | `width_legacy_v_chain_id_over` | refuse | `chain_id`, `signature`, `tx_decode` | refuse/chain_id | check | refuse | refuse/chain_id | PASS |
| 140 | `width_blob_fee_over` | refuse | `tx_decode`, `tx_type` | refuse/tx_type | check | refuse | refuse/tx_type | PASS |
| 141 | `width_access_list_exact` | accept | - | accept | - | accept | accept | PASS |
| 142 | `width_access_list_address_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 143 | `width_access_list_key_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 144 | `width_auth_chain_id_max` | accept | - | accept | - | accept | accept | PASS |
| 145 | `width_auth_chain_id_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 146 | `width_auth_nonce_max` | accept | - | accept | - | accept | accept | PASS |
| 147 | `width_auth_nonce_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 148 | `width_auth_y_parity_max` | accept | - | accept | - | accept | accept | PASS |
| 149 | `width_auth_y_parity_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 150 | `width_auth_r_max` | accept | - | accept | - | accept | accept | PASS |
| 151 | `width_auth_r_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 152 | `width_auth_s_max` | accept | - | accept | - | accept | accept | PASS |
| 153 | `width_auth_s_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 154 | `width_auth_address_over` | refuse | `tx_decode` | refuse/tx_decode | decode | refuse | refuse/tx_decode | PASS |
| 155 | `gov5_shape1_credit_to_fresh_account` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 156 | `gov5_shape2_credit_from_underfunded_type4` | refuse | `balance` | refuse/balance | check | refuse | refuse/balance | PASS |
| 157 | `gov5_shape3_credit_to_payee_delegated_in_block` | refuse | `authority_is_sender`, `balance` | refuse/authority_is_sender | check | refuse | refuse/balance | PASS |
| 158 | `gov5_shape4_authority_then_sender` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse | refuse/nonce | PASS |
| 159 | `gov5_shape4_self_sponsored` | refuse | `authority_is_sender` | refuse/authority_is_sender | check | refuse | refuse/nonce | PASS |
| 160 | `gov5_shape5_gas_between_intrinsic_and_floor` | refuse | `floor_gas` | refuse/floor_gas | check | refuse | refuse/floor_gas | PASS |
| 161 | `gov5_shape5_floor_over_cap` | refuse | `execution_gas_cap` | refuse/execution_gas_cap | check | refuse | refuse/execution_gas_cap | PASS |
| 162 | `order_envelope_before_transaction` | refuse | `chain_id`, `fee_cap_below_base_fee` | refuse/chain_id | check | refuse | refuse/fee_cap_below_base_fee | PASS |
| 163 | `order_transaction_lowest_index` | refuse | `fee_cap_below_base_fee`, `floor_gas`, `intrinsic_gas` | refuse/intrinsic_gas | check | refuse | refuse/intrinsic_gas | PASS |
| 164 | `order_within_transaction` | refuse | `fee_cap_below_base_fee`, `priority_fee_above_fee_cap` | refuse/priority_fee_above_fee_cap | check | refuse | refuse/priority_fee_above_fee_cap | PASS |
| 165 | `order_transaction_before_block_gas` | refuse | `block_gas`, `priority_fee_above_fee_cap` | refuse/block_gas | check | refuse | refuse/priority_fee_above_fee_cap | PASS |
| 166 | `order_block_gas_before_state` | refuse | `block_gas`, `nonce` | refuse/block_gas | check | refuse | refuse/nonce | PASS |
| 167 | `order_authority_before_state` | refuse | `authority_is_sender`, `nonce` | refuse/authority_is_sender | check | refuse | refuse/nonce | PASS |
| 168 | `order_code_before_nonce` | refuse | `nonce`, `sender_code` | refuse/sender_code | check | refuse | refuse/nonce | PASS |
| 169 | `order_state_before_balance` | refuse | `balance`, `nonce` | refuse/balance | check | refuse | refuse/balance | PASS |
| 170 | `open_transfer_to_max_balance` | open | - | accept | - | open | accept | OPEN (reported) |
| 171 | `open_reward_to_max_balance` | open | - | accept | - | open | accept | OPEN (reported) |

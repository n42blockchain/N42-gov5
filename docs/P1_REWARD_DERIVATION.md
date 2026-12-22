# Profile 1: block rewards and withdrawalsRoot (gov5 derivation)

On Profile 1 the header's `withdrawalsRoot` is the commitment to the block's
rewards list (B6). gov5 derives the list from the header and the chain
config, pays it in the hotstuff engine's `Finalize`, and at import requires
`hash(executed rewards) == hash(body rewards) == header.withdrawalsRoot`.
A client that only checks the body against the header will accept a block
with wrong amounts or recipients that gov5 refuses.

Vectors: `internal/testdata/profile1/rewards/p1_reward_vectors.json`
(schema `n42-p1-reward-vectors/1`, sha256 pinned in
`internal/profile1_reward_vectors_test.go`).

## Summary (for other clients)

```
if devBlockReward == 0: rewards = []
else: rewards = [ (header.coinbase,         devBlockReward),
                  (config.hotstuff.devFaucetAddress, devBlockReward) ]
item_i          = rlp([address_i (20-byte string), amount_i (RLP integer, wei)])
withdrawalsRoot = keccak256(item_0 || item_1 || ...)     # flat hash, not a trie
                = keccak256("") = 0xc5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470 if empty
```

No dependence on block number, epoch, fork, timestamp or transactions; no
sorting, no deduplication; transaction fees are not in the list.

## Source references

The reward logic is identical at `origin/main` (003dd39d) and at the pin
`9d2c521a`: `git diff 9d2c521a origin/main` over every file below touches only
`InitEngine` in `adapter.go` (+5 lines, a fault-tolerance check, before
`Finalize`) and `node.go` (an unwind hook in `Start`). So the lines in
`adapter.go` after line 209 are 5 lower at the pin; every other line is equal.

| What | main | 9d2c521a |
|---|---|---|
| hotstuff `Finalize` | internal/consensus/hotstuff/adapter.go:783 | :778 |
| staking reward call (`h.rewardFn`) | adapter.go:805 | :800 |
| dev reward gate `DevBlockReward.Positive()` | adapter.go:817 | :812 |
| coinbase entry appended | adapter.go:820 | :815 |
| faucet entry appended | adapter.go:826 | :821 |
| `withdrawalsRoot = DeriveSha(Rewards(rewards))` in `FinalizeAndAssemble` | adapter.go:914 | :909 |
| node reward function = `apos.DoReward` | internal/node/node.go:1768 | :1768 |
| `apos.DoReward` pays nothing without an `apos` section | internal/consensus/apos/consensus.go:110 | :110 |
| import: `Finalize` then `checkProfile1Rewards` | internal/state_processor.go:362, :370 | :362, :370 |
| `checkProfile1Rewards` (B6) | internal/profile1_rewards.go:27 | :27 |
| `Reward` struct | common/block/block.go:100 | :100 |
| `Rewards.EncodeIndex` (item encoding) | common/block/block.go:121 | :121 |
| block wire form, body `Rewards []*Reward` | common/block/block.go:176 | :176 |
| `DeriveShaWith` (flat keccak), `NilHash` | common/hash/hash.go:77, :102 | :77, :102 |
| `DevBlockReward` field (wei) | params/config.go:687 | :687 |
| `DevReward.Positive` | params/dev_reward.go:60 | :60 |
| P1: devBlockReward is a decimal string | params/profile1_validate.go:145 | :145 |
| P1: whole gwei, at most 2^64-1 gwei | params/profile1_validate.go:369 | :369 |
| P1: devFaucetAddress mandatory, non-zero | params/profile1_validate.go:374 | :374 |
| P1: every fork at 0 | params/profile1_validate.go:210 | :210 |
| P1: `ethELCompat` refused / `apos` refused | params/profile1_validate.go:297 / :273 | :297 / :273 |
| genesis `withdrawalsRoot` = empty trie root | internal/genesis_block.go:276 | :276 |

`origin/fix/p1-includability-final-rule` adds `Profile1HeaderRewards`
(internal/deferred_binding.go there) and
`TestProfile1HeaderRewardsMatchEngineFinalize`; it is the same derivation
written header-only. This branch does not merge it.

## Recipients and order

`Finalize` builds the list in this order:

1. The staking rewards of `apos.DoReward`. Empty on Profile 1: the profile
   refuses the `apos` section and `beijingBlock`, and `DoReward` returns
   nothing without them.
2. `(header.coinbase, devBlockReward)`, if `devBlockReward > 0`.
3. `(config.hotstuff.devFaucetAddress, devBlockReward)`, if
   `devBlockReward > 0` and the faucet is set and non-zero. On Profile 1 the
   faucet is mandatory and non-zero, so this entry is always there when entry 2
   is.

The list is not sorted (`Rewards.Less` exists but is not called on this path)
and not deduplicated.

## Amounts

- Source: `config.hotstuff.devBlockReward`, a decimal string of **wei**
  (a JSON number is refused on Profile 1). Both entries get the same amount.
- Valid values: a whole number of gwei, at most (2^64-1) gwei
  = 18446744073709551615000000000 wei. `"0"` is valid and means no rewards.
- No dependence on block number, epoch (`epochLength`), leader tenure, fork,
  timestamp or halving. Every fork is active from genesis on Profile 1
  (the config refuses any other value), so there is no fork boundary.
- No rounding: the amount is copied as is.
- `Reward.Amount` is a `*uint256.Int` in wei; the gwei limit is a config rule
  only. The commitment encodes wei.

## The Reward struct and its encoding

```go
type Reward struct {
    Address types.Address // 20 bytes
    Amount  *uint256.Int  // wei
}
```

There is no index field and no validator index (unlike an EIP-4895
withdrawal). The per-item encoding (`Rewards.EncodeIndex`) is

```
rlp([address, amount])
```

with `address` a 20-byte RLP string and `amount` an RLP integer: big-endian,
minimal (no leading zero bytes; the amount is never 0 in a list). Example, 1 ETH
to `0x0af6...d8b2`:
`de 94 0af682426022f37276f3576c7560158a4070d8b2 88 0de0b6b3a7640000`.
The block body carries the same list (block RLP
`[header, txs, verifiers, rewards, zkProof?]`, each reward encoded the same).

## withdrawalsRoot

`hash.DeriveSha(block.Rewards(list))`: **not a trie**. It is

```
keccak256(rlp(item_0) || rlp(item_1) || ...)
```

and `keccak256("")` (`0xc5d2...a470`, `NilHash`) for an empty list. The
Ethereum withdrawals trie and its empty root `0x56e8...b421` are not used for
blocks >= 1.

## Import (B6)

`checkProfile1Rewards(cfg, header, computed, body)`: on Profile 1 the header
must carry `withdrawalsRoot`, and both `DeriveSha(computed)` (what `Finalize`
paid) and `DeriveSha(body)` must equal it; otherwise `ErrProfile1Rewards`.
A wrong amount, recipient, order, a dropped or extra entry (zero-amount
included) changes the hash and is refused, even when the header and body agree
with each other.

## Edge cases

- **coinbase == faucet**: two entries with the same address, in the same
  order; the address is credited twice (vector `coinbase-is-faucet`).
- **Zero amount**: with `devBlockReward = "0"` both entries are omitted; the
  list is empty and the root is `keccak256("")`. A zero-amount entry is never
  produced, and one in a body is refused.
- **Genesis (block 0)**: no rewards; its header carries the Ethereum empty trie
  root `0x56e81f17...b421` (written by the genesis builder, not by
  `DeriveSha`). Block 1 is an ordinary block with the full list (vector
  `block-1`).
- **No faucet in the config**: refused by the Profile-1 config check
  (`devFaucetAddress` mandatory and non-zero), so never seen on Profile 1. Off
  Profile 1 the faucet entry is simply omitted.
- **Transaction fees**: not in the list. Priority fees go to the coinbase
  during transaction execution (base fee burned as on Ethereum); they are
  part of the state root only.
- **ethELCompat**: refused on Profile 1 (it would disable all native rewards).

## Vectors and tests

- `internal/profile1_reward_vectors_test.go`, `TestProfile1RewardVectors`:
  generates every vector by running the hotstuff engine's `Finalize` with the
  node's reward function (`apos.DoReward`) on
  `internal/testdata/profile1/standard_genesis.json` (and variants that change
  only `devBlockReward`, each passing the Profile-1 config checks), recomputes
  the root independently as keccak256 of the concatenated RLP items, and keeps
  the file byte-equal with a pinned sha256.
  `N42_UPDATE_P1_REWARD_VECTORS=1` rewrites the file (then update the pin).
- `internal/profile1_reward_crosscheck_test.go`,
  `TestProfile1RewardVectorsMatchEngineBlocks`: builds the blocks with
  `FinalizeAndAssemble` on one state per config, in block order, and checks
  the returned and body rewards, the stamped `withdrawalsRoot`, the balance
  credits, `checkProfile1Rewards` accepting the vector list and refusing
  mutated ones (amount +1 wei / -1 gwei, recipient changed, entry dropped or
  added, zero-amount entry, order swapped; both with the original header and
  with a header re-committed to the mutated list).
- The vector file also lists the refused config changes
  (`refusedConfigs`): absent or zero faucet, non-gwei or too large reward, a
  JSON-number reward, an `apos` section, `ethELCompat`, a fork after genesis.

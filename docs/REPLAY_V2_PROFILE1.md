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

## The rules of the history

A profile-1 genesis has two times: S = `shanghaiTime` = `cancunTime` =
`pragueTime` = `osakaTime`, and T = `amsterdamTime`, S <= T. Transactions run
under London before S, under Osaka from S on and under Amsterdam from T on.
Block form and system calls are the profile's own from block 0. With S at the
source's own fork and T after the source head the history runs under the rules
it was made under. So:

- the target has one block for each source block, with the same number and the
  same transactions after the funder's; a missing source block stops the run;
- every outcome before T must equal the source's: status, gas used and logs of
  each receipt. `p1Diag` counts `src_receipt_equal` and
  `src_receipt_diff_<fields>`, and the log names the first 1,000 differences.
  Where the source stored no receipts, the receipts root tells the same
  (`ReceiptMismatch`; the funder's gas is taken out);
- a trial under another chain id differs where a contract checks signatures
  that hold the chain id;
- the base fee follows from the parent header, so an effective gas price can
  differ from the source's. No account of the source gets another balance by
  it: only the burnt sum and the tips differ.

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

The original chain-94 APoS database has no Prague activation. Standard
Profile 1 charges 2,640 extra gas across seven transactions through block
14,803,568. For historical receipt comparison use the
[offline replay build](../scripts/replay-chain94/README.md) with a fresh target.

## Genesis and funding file

`replay-p1-genesis` reads the source and writes two files:

- **The genesis** holds the four Prague system contracts, the grant of block
  7,601,200 (`0x4f88c44e...f091`), which came without a transaction, and one
  funder.
- **The funding file** (`--funding-out`, public data) lists every other coin
  that the source did not move by a transaction: the balances of the source's
  own genesis, the body rewards (historic APoS rewards), the tips of the
  source's block producers, and the dev faucet's sum if the standard genesis
  names one. Each entry has the source block that needs it, the address and
  the sum in wei. The funder's balance covers all of them and their gas.

The tips are counted from the source through `--source-to`: gas used times
min(tip cap, fee cap - base fee), for the account that sealed the block. The
gas comes from the source's receipts. For blocks the source holds no receipts
of, `--gas-from` names the datadir of a chain that was replayed from the same
source; it is only read. Receipts must hash to the source header's receipts
root (a replay's EIP-7623 floor and funder transfers are taken out first). If
one transaction's gas is missing, the tool stops and writes nothing.

A validator's address in the genesis receives the tips of the blocks it leads.
By default it is the hash of the BLS public key, and no account key exists for
it. `--payout-file` takes a JSON list of ordinary addresses instead, one for
each validator, in the order of the secrets file. Zero, repeated and BLS-hash
addresses are refused.

The replay signs the entries as ordinary transfers of the funder (type 2, one
wei tip, fee cap of the file) at the start of the replayed blocks. A block
takes as many as fit within the gas target beside its own transactions, so
they do not raise the base fee. A transfer that does not apply and succeed
stops the run. The target records a digest of the funding and the rules (the
chain config); every later run on it must use the same genesis, funding file
and funder key. No run goes past the source block that the file pays for: to
follow a longer source, make the genesis and the target again.

## Keys

- The validator BLS keys, the committee-pool seed and the funder key are
  secret and local only. The genesis embeds the seed
  (`committeePool.seedHex`), so a genesis built with it is secret too, and so
  is a target built from it. Never commit, log or copy them into shared
  directories.
- `replay-p1-genesis` reads them from files, never prints them, and writes the
  genesis mode 0600. `--new-prelude-funder-key <file>` generates a funder key,
  mode 0600, and prints only its address.
- `--chain-id <id>` makes a throwaway chain. It needs its own seed, validator
  and funder key files, and refuses files from the `.n42-secrets` directory;
  chain 94 in turn takes key files from there only. The check goes by path: it
  does not recognise a copy of a live key elsewhere. The replay takes the id
  from the genesis. Source transactions keep their chain-94 signatures and
  execute with the stored sender, so the result starts from a datadir or a
  bundle but cannot be re-imported block by block.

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
# genesis (secret inputs, secret output) and funding file (public)
replay-p1-genesis --std <standard genesis with S and T> \
  --pool-seed-file <secrets>/committee-pool-seed.hex \
  --validator-secrets-file <secrets>/validator-bls-secrets.json \
  --prelude-funder-key <secrets>/prelude-funder.key \
  --source <chain-94 datadir copy> --source-to <head> \
  --gas-from <replayed datadir, if the source lacks receipts> \
  --funding-out funding.json --out <secrets>/p1-genesis-secret.json

# replay (QMDB; the target is bound as chain "private", profile n42)
n42 replay-v2 --source <src> --target <dst> --tree qmdb --chain mainnet_qmdb_staggered \
  --p1-genesis <secrets>/p1-genesis-secret.json \
  --p1-validator-keys <secrets>/validator-bls-secrets.json \
  --p1-funding funding.json --p1-prelude-funder-key <secrets>/prelude-funder.key \
  --from 1 --to <head>

# follower audit of every block; prints what the accounts of the genesis and the validators hold
n42 replay-v2-p1-audit --target <dst> --p1-genesis <genesis> --workers 16
```

An interrupted replay goes on with the same command. Blocks after the last
written batch are signed again, with the same bytes.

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

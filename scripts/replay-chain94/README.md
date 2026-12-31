# Chain 94 offline replay

This audit build targets the original APoS chain through height 14,803,568.
Keep the executable and its target database separate from production nodes.
The standard build, chain specifications and live validation rules are unchanged.

The source's fast2 execution charged the calldata floor only when PragueTime
was set and active. The source has no PragueTime. Profile 1 inherits Prague
from Osaka. For the original transactions of this source, the overlay omits
the EIP-7623 floor check and its minimum charge during historical execution.
Other Prague behavior is unchanged. Funder transfers and Amsterdam execution
keep their usual fees. A distinct rules digest prevents resuming the funded
target under the standard execution policy.

From the repository root, with a CGO toolchain for the host:

```sh
out=$(mktemp -d)
python3 scripts/replay-chain94/overlay.py "$out"
go test -overlay="$out/overlay.json" -vet=off -tags nosqlite,noboltdb -count=1 \
  -run 'Test(Chain94.*|P1Floor.*|P1Funding.*|P1SourceDiff|P1RangeAndRulesAreKept|Profile1AmsterdamTime|.*EIP7623.*|EIP7976FloorDataGas|Payer.*|LeanGenesis)$' \
  ./internal ./internal/replay ./params ./internal/vm ./cmd/replay-p1-genesis
go build -tags nosqlite,noboltdb -overlay="$out/overlay.json" -o "$out/n42-history" ./cmd/n42
go build -tags nosqlite,noboltdb -o "$out/replay-p1-genesis" ./cmd/replay-p1-genesis
```

Use the [funded replay procedure](../../docs/REPLAY_V2_PROFILE1.md) with a fresh
private working directory, disposable keys and a read-only source snapshot.
Use chain ID 94, 4,000 ms slots, S = 1774693790, T = 1797918798, no dev faucet
balance, and the same source cutoff for funding and replay. Run the offline
binary only for replay-v2. Check for the "chain 94 source verified" log entry.

At this cutoff the standard floor adds 2,640 gas across seven successful
transactions. Compare the original transactions by hash, status, gas and logs
after excluding funding transfers. Matching receipts alone does not establish
balance equality. This build does not change reward or priority fee accounting.

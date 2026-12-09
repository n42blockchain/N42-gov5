# holiman/uint256 v1.2.3 -> v1.3.2

From v1.3, `String`, `MarshalText` and `MarshalJSON` of `uint256.Int` emit
decimal (v1.2 emitted 0x hex), and `UnmarshalText` / `UnmarshalJSON` accept
more input. Arithmetic, RLP, SSZ, `Bytes32` and `ToBig` are byte-identical
(differential fuzz, 3.2M iterations). Genesis hashes are pinned by
`internal/node` `TestGenesisHashesPinnedForUint256`.

Rule: never rely on the changed methods for wire, hashed or stored output; use
`.Hex()` / `.Dec()` explicitly, or give the type a `MarshalJSON` through
`hexutil.MarshalJSONHexU256`. `internal/rpcjsoncheck` guards the RPC side: a
new RPC service, pushed payload, interface-typed result or `jsonrpc.API`
registration fails it until reviewed.

Source of the lists below: the reviewer's report for merge candidate 8094c733
(`gov5-uint256-upgrade-review-8094c733.md`, sections "Findings" and
"Changed-method selectors").

## Wider input acceptance

`UnmarshalJSON` / `UnmarshalText` now also accept decimal strings and bare JSON
numbers, besides 0x hex. No input that was valid before changes value, so no action
is needed; the only effect is that those inputs are no longer rejected:

- RPC params: `BridgeAPI.Send` amount, the `SendUserOperationArgs` quantity
  fields, the Header/Block JSON taken by `EngineAPIV1.ImportSynced*`.
- MEV relay bids: `internal/mev/boost.go` (lines 290 and 362 at 8094c733).
- `EntireCode` JSON read by `cmd/verify/main.go` and `cmd/evmsdk/common_verify.go`.

Also `SetFromHex` now leaves the receiver untouched on error (v1.2.3 zeroed it);
every caller checks the error.

## Strings that now print decimal

Explicit `String()` calls on `*uint256.Int` in about 100 places print decimal
instead of 0x hex:

- CLI tools under `cmd/` (51 sites): `body-cmp` (25), `headerc-bodyc-probe` (8),
  `qs-canon-probe`, `snapshot-verify`, `n42-snapshot-verify`, `dump-tx`,
  `acct-probe` and a few single-site probes.
- Log and error strings (about 44 sites): `internal/mev`, `internal/ai`,
  `internal/vm`, `internal/consensus`, `internal/api`, `internal/bundler`,
  `internal/datc`, `internal/replay`, block-import and reorg audit logs in
  `internal/blockchain*.go`, `lib/trie`, `lib/commitment`, `modules/state`,
  `contracts/deposit`.
- JSON-format logs: the logrus JSON formatter (`log/root.go`) renders a
  `*uint256.Int` field as decimal.

`fmt` verbs (`%v %s %d %x`) on `*uint256.Int` are unchanged (it implements
`fmt.Formatter` in both versions).

No program may parse these strings; no script in `scripts/` does. Tooling that
needs a machine-readable quantity must use the RPC (hex) or an explicit
`.Hex()` / `.Dec()`.

## JS tracers

`ctx.gasPrice` in custom JS tracers is a bigint object (as in go-ethereum): it
stringifies as decimal and supports arithmetic and comparison. Under v1.2.3 it
was the raw Go value and stringified as 0x hex. See
`internal/tracers/js/gasprice_test.go`.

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

## Explicit String() calls and log fields keep their v1.2.3 text

Every explicit `String()` call on a `uint256.Int` / `*uint256.Int` in non-test
code (95 call sites, found with a go/types sweep) was changed to `Hex()`, so
the text is byte-identical to v1.2.3, where `String()` was `return z.Hex()`
("0x0" for zero). Affected: error texts (RPC gas price ceiling in
`internal/api`, deferred-includable cost, bundler balance, agent wallet policy,
block-number prefixes in `internal/blockchain*.go`), log fields, debug dumps
(`lib/trie`, `lib/commitment`, `modules/state`) and the `cmd/` probe tools.
`TestCheckTxFeeErrorTextIsHex` pins the RPC error text. A new explicit
`String()` on a uint256 value would print decimal; use `.Hex()` or `.Dec()`
deliberately. `make uint256-sweep` (`scripts/uint256-sweep.sh`, ~3 s warm) is the
type-checked guard: it fails on a new explicit `String` / `MarshalText` /
`MarshalJSON` on a uint256 value in non-test code, and on any edit to a producer
listed in `tools/uint256sweep/producers.txt` (the functions behind the
`internal/rpcjsoncheck` interface allowlists; re-review, then
`make uint256-sweep-update`). The tool is its own module (`tools/uint256sweep`),
so `go.mod` gains no dependency.

Log fields that carry a `*uint256.Int` straight into a logger are converted
centrally, so they print as under v1.2.3 in every formatter:

- `log/logrus.go` (the logrus wrapper): the field is wrapped in `jsonHexU256`,
  so the `JSONFormatter` emits the quoted 0x hex string; the text, prefixed and
  pretty formatters keep printing decimal (`%v` goes through `Format`, which is
  identical in both versions).
- `lib/log/v3/format.go` (`formatShared`): a `*uint256.Int` renders as 0x hex in
  the terminal, logfmt and JSON formats; a nil pointer renders `nil`.

A `uint256.Int` held by value prints as its word array and a nil pointer as
null in both versions. Tests: `log/uint256_fields_test.go` and
`lib/log/v3/uint256_test.go` pin the literals measured against both versions.

`fmt` verbs are unchanged: `%v %s %d %x %X %#x %q %+v`, `Sprint`, `Println` and
structs holding a `uint256.Int` print the same under both versions, because
`*Int.Format` delegates to `big.Int` in both (checked with a program built
against each version).

What still differs from v1.2.3: only the JS tracer values below (`ctx.gasPrice`
and `db.getBalance`), and the wider input acceptance above. A bare
`uint256.Int` marshalled by `encoding/json` outside the logger would be decimal;
none is reachable from an RPC result (`internal/rpcjsoncheck`).

## JS tracers

`db.getBalance(addr)` returns a bigint (v1.2.3 passed the hex String() to the
bigint parser and failed). `ctx.gasPrice` in custom JS tracers is a bigint object (as in go-ethereum): it
stringifies as decimal and supports arithmetic and comparison; a TxContext
without a gas price reads as zero. Under v1.2.3 it
was the raw Go value and stringified as 0x hex. See
`internal/tracers/js/gasprice_test.go`.

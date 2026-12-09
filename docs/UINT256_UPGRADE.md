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

## Explicit String() calls keep their hex text

Every explicit `String()` call on a `uint256.Int` / `*uint256.Int` in non-test
code (95 call sites in 67 lines, found with a go/types sweep) was changed to
`Hex()`, so the text is byte-identical to v1.2.3, where `String()` was
`return z.Hex()` (so "0x0" for zero). Affected: error texts (RPC gas price
ceiling in `internal/api`, deferred-includable cost, bundler balance, agent
wallet policy, block-number prefixes in `internal/blockchain*.go`), log fields
(`internal/mev`, `internal/consensus`, `internal/vm`, ...), debug dumps
(`lib/trie`, `lib/commitment`, `modules/state`) and the `cmd/` probe tools.
`TestCheckTxFeeErrorTextIsHex` pins the RPC error text. A new explicit
`String()` on a uint256 value would print decimal; use `.Hex()` or `.Dec()`
deliberately (there is no in-tree type-checked guard; the sweep needs
`golang.org/x/tools/go/packages`, which is only an indirect dependency).

`fmt` verbs are unchanged: `%v %s %d %x %X %#x %q %+v`, `Sprint`, `Println` and
structs holding a `uint256.Int` print the same under both versions, because
`*Int.Format` delegates to `big.Int` in both (checked with a program built
against each version). Only `String()`, `MarshalText` and `MarshalJSON` changed.

What still differs after this change:

- Nothing from explicit calls.
- Log fields that carry a `*uint256.Int` directly (`log.Info(msg, "k", v)`,
  about 78 arguments, mainly `internal/blockchain.go`, `internal/txspool`,
  `internal/sync/initialsync`) go through `%v` in the text/pretty formatters
  (unchanged), but the logrus `JSONFormatter` (`log/root.go`) marshals them with
  `MarshalJSON`, which is decimal now. Log output only; no program parses it.
- `MarshalText` / `MarshalJSON` of a bare `uint256.Int` anywhere else: none
  found in RPC results (`internal/rpcjsoncheck` guards this).

## JS tracers

`ctx.gasPrice` in custom JS tracers is a bigint object (as in go-ethereum): it
stringifies as decimal and supports arithmetic and comparison. Under v1.2.3 it
was the raw Go value and stringified as 0x hex. See
`internal/tracers/js/gasprice_test.go`.

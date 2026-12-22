# CI debt (non-blocking Lint and Security Scan)

The Lint and Security Scan jobs in `.github/workflows/main.yml` are `continue-on-error: true`
until the findings below are paid down. Counts are from run 46458259659 (commit pin);
note golangci-lint caps output at 50 findings per linter, so errcheck, misspell,
staticcheck are at least 50.

## golangci-lint (251 reported)

| Linter | Count |
|---|---|
| errcheck | 50 |
| misspell | 50 |
| staticcheck | 50 |
| ineffassign | 42 |
| prealloc | 32 |
| unconvert | 10 |
| gosec | 7 |
| goimports | 6 |
| gofmt | 4 |

### errcheck (50)

- `cmd/cidx-inspect/main.go:243:12: Error return value of `f.ReadAt` is not checked`
- `cmd/hotstuff-testnet/main.go:25:13: Error return value of `os.MkdirAll` is not checked`
- `cmd/hotstuff-testnet/main.go:57:14: Error return value of `os.MkdirAll` is not checked`
- `cmd/hotstuff-testnet/main.go:59:15: Error return value of `os.WriteFile` is not checked`
- `cmd/hotstuff-testnet/main.go:116:14: Error return value of `os.WriteFile` is not checked`

### misspell (50)

- `cmd/gengenesis/alloc_data.go:3:64842: `ect` is a misspelling of `etc``
- `cmd/n42-eth-sim/main.go:75:44: `summarises` is a misspelling of `summarizes``
- `cmd/n42-eth-sim/main.go:159:17: `initialise` is a misspelling of `initialize``
- `cmd/n42-eth-sim/scenario/scenario.go:60:8: `initialises` is a misspelling of `initializes``
- `cmd/n42-jmt-from-reth/main.go:159:64: `amortisation` is a misspelling of `amortization``

### staticcheck (50)

- `cmd/n42-jmt-from-reth/main.go:145:28: QF1008: could remove embedded field "MemStore" from selector`
- `cmd/utils/prompt/prompter.go:125:11: QF1008: could remove embedded field "State" from selector`
- `cmd/utils/prompt/prompter.go:135:12: QF1008: could remove embedded field "State" from selector`
- `cmd/utils/prompt/prompter.go:143:18: QF1008: could remove embedded field "State" from selector`
- `crypto/bls/lbs_ntest.go:60:6: ST1003: should not use underscores in Go names; func TestAggregateVerify_CompressedSignatures2 should be TestAggregateVerifyCompressedSignatures2`

### ineffassign (42)

- `cmd/ethexec/main.go:2539:7: ineffectual assignment to v`
- `cmd/ethexec/main.go:2541:8: ineffectual assignment to v`
- `cmd/ethexec/main.go:2718:12: ineffectual assignment to cerr`
- `cmd/n42/dbcmd.go:402:9: ineffectual assignment to err`
- `cmd/storage-encode-spike/main.go:186:2: ineffectual assignment to t0`

### prealloc (32)

- `cmd/block-stats/main.go:67:6: Consider preallocating stats with capacity len(cands)`
- `cmd/bodyc-f2-proto/main.go:183:8: Consider preallocating b with capacity len(colType) + len(colCreate) + len(colNonce) + len(colGas) + len(colValue) + len(colCap) + len(colTip) + len(colCalldata) + len(colAccess)`
- `cmd/clef/signer.go:315:6: Consider preallocating domainData`
- `cmd/clef/signer.go:329:6: Consider preallocating msgData`
- `cmd/clef/signer.go:342:6: Consider preallocating rawData`

### unconvert (10)

- `common/types/hash.go:129:63: unnecessary conversion`
- `internal/avm/abi/topics.go:68:42: unnecessary conversion`
- `lib/commitment/hex_patricia_hashed.go:2500:20: unnecessary conversion`
- `lib/commitment/hex_patricia_hashed.go:2647:52: unnecessary conversion`
- `lib/qmdb/flatindex.go:68:21: unnecessary conversion`

### gosec (7)

- `cmd/diff-cs/main.go:27:2: G108: Profiling endpoint is automatically exposed on /debug/pprof`
- `cmd/eth-el/main.go:19:2: G108: Profiling endpoint is automatically exposed on /debug/pprof`
- `cmd/ethexec/main.go:20:2: G108: Profiling endpoint is automatically exposed on /debug/pprof`
- `cmd/n42/app.go:28:2: G108: Profiling endpoint is automatically exposed on /debug/pprof`
- `cmd/n42/replay_v2_cmd.go:19:2: G108: Profiling endpoint is automatically exposed on /debug/pprof`

### goimports (6)

- `crypto/bls/bls_wrappers_test.go:16:1: File is not properly formatted`
- `crypto/bls/lbs_ntest.go:10:1: File is not properly formatted`
- `crypto/bls/lbs_test.go:9:1: File is not properly formatted`
- `crypto/dilithium/mode3/internal/dilithium.go:6:1: File is not properly formatted`
- `crypto/keccakf1600/f1600x.go:20:1: File is not properly formatted`

### gofmt (4)

- `crypto/bls/bls_wrappers_test.go:131:1: File is not properly formatted`
- `internal/ethel/snapshotprestart/snapshotprestart.go:5:1: File is not properly formatted`
- `internal/ethel/snapshotprestart/snapshotprestart_test.go:373:1: File is not properly formatted`
- `internal/ethel/snapshotprestart/strategy.go:59:1: File is not properly formatted`

## gosec (34 issues, `-severity high -confidence high`)

| Rule | Count | Meaning |
|---|---|---|
| G703 | 25 | Path traversal via taint analysis (os.Create, os.Open, ... on tool-supplied paths) |
| G108 | 7 | net/http/pprof imported in main packages (cmd/diff-cs, cmd/eth-el, cmd/ethexec, cmd/n42, cmd/n42/replay_v2_cmd.go, ...) |
| G704 | 2 | SSRF via taint analysis (e.g. cmd/stresstest/main.go:158 http.Client.Post) |

Examples:

- `cmd/code-import2fz/main.go:352` G703 `os.Create(name)`
- `cmd/stresstest/main.go:158` G704 `(*net/http.Client).Post`
- `cmd/n42/app.go:28` G108 pprof endpoint exposed
- `cmd/eth-el/main.go:19` G108 pprof endpoint exposed
- `cmd/ethexec/main.go:20` G108 pprof endpoint exposed

gosec also prints "missing function body" build errors for the assembly stub packages
(crypto/blake2b, crypto/kyber, lib/crypto/bn256/cloudflare, ...); these are an artifact
of its type-checking without the asm files, not findings.


## Known races (quarantined tests)

- `internal` `TestPrefetcher_ConcurrentPrefetchCalls`: shared MDBX cursor race
  (`internal/prefetcher.go`, "RACE, UNFIXED"). Skipped only under `-race`.
- `modules/state/commitment` `TestQMDBLatestAccountSource_ConcurrentWithWriter`:
  reader-vs-eviction race in `modules/state/commitment/qmdb_latest_source.go`
  ("live entry ... not recoverable from the store", ~12% of runs). Only reachable
  with the experimental `N42_STATE_READ_QMDB=1` mode, which profile 1 refuses.
  Skipped unless `N42_RUN_KNOWN_RACES=1`.

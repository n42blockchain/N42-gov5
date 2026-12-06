package vm

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/metrics"
)

// guardCodeA returns 0x2a in a 32-byte word and fuses nothing.
var guardCodeA = []byte{
	byte(PUSH1), 0x2a, byte(PUSH1), 0, byte(MSTORE), // 0
	byte(PUSH1), 32, byte(PUSH1), 0, byte(RETURN), // 5
}

// guardCodeB is as long as A and fuses its PUSH1+JUMPI at pc 2. A run of A's
// bytes through B's view dispatches that synthetic opcode on A's PUSH1 at
// pc 2 and diverges from A's real behaviour.
var guardCodeB = []byte{
	byte(PUSH1), 1, byte(PUSH1), 6, byte(JUMPI), // 0
	byte(STOP),     // 5
	byte(JUMPDEST), // 6
	byte(STOP), byte(STOP), byte(STOP),
}

// runGuardContract runs code under the claimed hash straight through the
// interpreter, so the hash need not match the code.
func runGuardContract(t *testing.T, code []byte, hash types.Hash) ([]byte, uint64, error) {
	t.Helper()
	evm, _ := newCreateTestEVM(t, testParisCreateChainConfig())
	caller := types.HexToAddress("0x7000000000000000000000000000000000000007")
	target := types.HexToAddress("0x8000000000000000000000000000000000000008")
	c := NewContract(AccountRef(caller), AccountRef(target), uint256.NewInt(0), 100000, false)
	c.SetCallCode(&target, hash, code)
	ret, err := evm.interpreter.Run(c, nil, false)
	return ret, c.Gas, err
}

// runGuardUnfused runs code with fusion disabled.
func runGuardUnfused(t *testing.T, code []byte, hash types.Hash) ([]byte, uint64, error) {
	t.Helper()
	saved := GlobalCodeAnalysisCache
	GlobalCodeAnalysisCache = nil
	defer func() { GlobalCodeAnalysisCache = saved }()
	return runGuardContract(t, code, hash)
}

func TestExecViewRefusesCodeHashMismatch(t *testing.T) {
	saved := GlobalCodeAnalysisCache
	GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)
	defer func() { GlobalCodeAnalysisCache = saved }()

	hashA := crypto.Keccak256Hash(guardCodeA)
	if fuseCode(guardCodeB, codeBitmap(guardCodeB))[2] != byte(fusedPush1Jumpi) {
		t.Fatal("test setup: B must fuse at pc 2")
	}

	// The guard matters because a wrong view cached under hashA would be
	// served to A: A's bytes run through B's view do not behave like A.
	wantA, gasA, errA := runGuardUnfused(t, guardCodeA, hashA)
	if errA != nil || len(wantA) != 32 || wantA[31] != 0x2a {
		t.Fatalf("test setup: unfused A = %x, %v", wantA, errA)
	}
	poisoned := NewCodeAnalysisCache(16)
	poisoned.putVerified(hashA, guardCodeA, codeBitmap(guardCodeB), fuseCode(guardCodeB, codeBitmap(guardCodeB)))
	GlobalCodeAnalysisCache = poisoned
	if ret, gas, err := runGuardContract(t, guardCodeA, hashA); sameOutcome(ret, gas, err, wantA, gasA, errA) {
		t.Fatal("test setup: A through B's view must differ from A")
	}
	GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)

	// B claims A's hash on a cache miss: it runs unfused, the mismatch is
	// counted, and nothing is cached under hashA.
	before := metrics.EVMFusedViewHashMismatch.Get()
	retB, gasB, errB := runGuardContract(t, guardCodeB, hashA)
	wantB, wantGasB, wantErrB := runGuardUnfused(t, guardCodeB, hashA)
	if !sameOutcome(retB, gasB, errB, wantB, wantGasB, wantErrB) {
		t.Fatalf("mismatched B: got (%x, %d, %v), unfused (%x, %d, %v)", retB, gasB, errB, wantB, wantGasB, wantErrB)
	}
	if got := metrics.EVMFusedViewHashMismatch.Get() - before; got != 1 {
		t.Fatalf("mismatch counter advanced by %d, want 1", got)
	}
	if e := GlobalCodeAnalysisCache.entry(hashA); e != nil {
		t.Fatalf("an entry was cached under the mismatched hash: %+v", e)
	}

	// A under its own hash then fuses normally and behaves like A.
	retA, gotGasA, gotErrA := runGuardContract(t, guardCodeA, hashA)
	if !sameOutcome(retA, gotGasA, gotErrA, wantA, gasA, errA) {
		t.Fatalf("A after the refused B: got (%x, %d, %v), want (%x, %d, %v)", retA, gotGasA, gotErrA, wantA, gasA, errA)
	}
	if got := metrics.EVMFusedViewHashMismatch.Get() - before; got != 1 {
		t.Fatalf("a matching hash advanced the mismatch counter (total %d)", got)
	}
}

func TestExecViewMatchingHashStillFuses(t *testing.T) {
	saved := GlobalCodeAnalysisCache
	GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)
	defer func() { GlobalCodeAnalysisCache = saved }()

	hashB := crypto.Keccak256Hash(guardCodeB)
	before := metrics.EVMFusedViewHashMismatch.Get()
	view := execView(&Contract{Code: guardCodeB, CodeHash: hashB})
	if view[2] != byte(fusedPush1Jumpi) {
		t.Fatalf("matching hash: view not fused: %x", view)
	}
	e := GlobalCodeAnalysisCache.entry(hashB)
	if e == nil || e.fused == nil || e.fused[2] != byte(fusedPush1Jumpi) {
		t.Fatal("matching hash: fused view not cached")
	}
	if metrics.EVMFusedViewHashMismatch.Get() != before {
		t.Fatal("matching hash advanced the mismatch counter")
	}
}

// guardCodeLonger is one byte longer than guardCodeB and does not fuse.
var guardCodeLonger = append(append([]byte(nil), guardCodeA...), byte(STOP))

// withGuardCache installs a fresh cache holding guardCodeB's fused view under
// its own hash and returns that hash and entry.
func withGuardCache(t *testing.T) (types.Hash, *codeEntry) {
	t.Helper()
	saved := GlobalCodeAnalysisCache
	GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)
	t.Cleanup(func() { GlobalCodeAnalysisCache = saved })
	hashB := crypto.Keccak256Hash(guardCodeB)
	if _, _, err := runGuardContract(t, guardCodeB, hashB); err != nil {
		t.Fatalf("test setup: B: %v", err)
	}
	e := GlobalCodeAnalysisCache.entry(hashB)
	if e == nil || !e.hasFP || e.fused == nil || e.fused[2] != byte(fusedPush1Jumpi) {
		t.Fatalf("test setup: B's fused view not cached: %+v", e)
	}
	return hashB, e
}

// checkHitMismatch runs code under the hash of the cached guardCodeB and
// expects an unfused run, one counted mismatch and B's entry untouched.
func checkHitMismatch(t *testing.T, code []byte) {
	hashB, entryB := withGuardCache(t)
	before := metrics.EVMFusedViewHashMismatch.Get()
	ret, gas, err := runGuardContract(t, code, hashB)
	want, wantGas, wantErr := runGuardUnfused(t, code, hashB)
	if !sameOutcome(ret, gas, err, want, wantGas, wantErr) {
		t.Fatalf("mismatched code on a hit: got (%x, %d, %v), unfused (%x, %d, %v)", ret, gas, err, want, wantGas, wantErr)
	}
	if got := metrics.EVMFusedViewHashMismatch.Get() - before; got != 1 {
		t.Fatalf("mismatch counter advanced by %d, want 1", got)
	}
	if e := GlobalCodeAnalysisCache.entry(hashB); e != entryB {
		t.Fatalf("B's entry was replaced: %+v", e)
	}
	if GlobalCodeAnalysisCache.Size() != 1 {
		t.Fatalf("cache holds %d entries, want 1", GlobalCodeAnalysisCache.Size())
	}

	// B still fuses from its untouched entry and behaves like B.
	if view := execView(&Contract{Code: guardCodeB, CodeHash: hashB}); view[2] != byte(fusedPush1Jumpi) {
		t.Fatalf("B after the refused hit: view not fused: %x", view)
	}
	retB, gasB, errB := runGuardContract(t, guardCodeB, hashB)
	wantB, wantGasB, wantErrB := runGuardUnfused(t, guardCodeB, hashB)
	if !sameOutcome(retB, gasB, errB, wantB, wantGasB, wantErrB) {
		t.Fatalf("B after the refused hit: got (%x, %d, %v), want (%x, %d, %v)", retB, gasB, errB, wantB, wantGasB, wantErrB)
	}
	if got := metrics.EVMFusedViewHashMismatch.Get() - before; got != 1 {
		t.Fatalf("B's own runs advanced the mismatch counter (total %d)", got)
	}
}

func TestExecViewHitRefusesDifferentLength(t *testing.T) {
	checkHitMismatch(t, guardCodeLonger)
}

func TestExecViewHitRefusesDifferentFingerprint(t *testing.T) {
	// guardCodeA is as long as B and differs in its first bytes; run through
	// B's view it diverges from A (TestExecViewRefusesCodeHashMismatch).
	if len(guardCodeA) != len(guardCodeB) || fingerprintOf(guardCodeA) == fingerprintOf(guardCodeB) {
		t.Fatal("test setup: A must match B's length and differ in fingerprint")
	}
	checkHitMismatch(t, guardCodeA)
}

// jumpdestRun is code whose every byte is a JUMPDEST, so every position is
// code; in guardCodeB positions 1 and 3 are push data.
func jumpdestRun(n int) []byte {
	code := make([]byte, n)
	for i := range code {
		code[i] = byte(JUMPDEST)
	}
	return code
}

func newBitmapContract(code []byte, hash types.Hash) *Contract {
	return &Contract{Code: code, CodeHash: hash, jumpdests: make(map[types.Hash][]uint64)}
}

func TestIsCodeHitRefusesMismatchedCode(t *testing.T) {
	for _, n := range []int{len(guardCodeB), len(guardCodeB) + 1} {
		saved := GlobalCodeAnalysisCache
		GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)

		hashB := crypto.Keccak256Hash(guardCodeB)
		if c := newBitmapContract(guardCodeB, hashB); c.isCode(1) || !c.isCode(6) {
			t.Fatal("test setup: B's bitmap is wrong")
		}
		entryB := GlobalCodeAnalysisCache.entry(hashB)
		if entryB == nil || !entryB.hasFP || entryB.fused != nil {
			t.Fatalf("test setup: B's bitmap-only entry not cached: %+v", entryB)
		}

		code := jumpdestRun(n)
		before := metrics.EVMFusedViewHashMismatch.Get()
		c := newBitmapContract(code, hashB)
		if !c.isCode(1) || !c.isCode(3) {
			t.Fatalf("len %d: mismatched code validated against B's bitmap", n)
		}
		if got := metrics.EVMFusedViewHashMismatch.Get() - before; got != 1 {
			t.Fatalf("len %d: mismatch counter advanced by %d, want 1", n, got)
		}
		if e := GlobalCodeAnalysisCache.entry(hashB); e != entryB {
			t.Fatalf("len %d: B's entry was replaced", n)
		}
		if GlobalCodeAnalysisCache.Size() != 1 || len(c.jumpdests) != 0 {
			t.Fatalf("len %d: the mismatched bitmap was cached", n)
		}
		// B keeps its own bitmap.
		if c := newBitmapContract(guardCodeB, hashB); c.isCode(1) || !c.isCode(6) {
			t.Fatalf("len %d: B's bitmap changed", n)
		}
		GlobalCodeAnalysisCache = saved
	}
}

func TestIsCodeMissRefusesHashMismatch(t *testing.T) {
	saved := GlobalCodeAnalysisCache
	GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)
	defer func() { GlobalCodeAnalysisCache = saved }()

	hashB := crypto.Keccak256Hash(guardCodeB)
	before := metrics.EVMFusedViewHashMismatch.Get()
	c := newBitmapContract(jumpdestRun(len(guardCodeB)), hashB)
	if !c.isCode(1) {
		t.Fatal("mismatched code: wrong jump validation")
	}
	if got := metrics.EVMFusedViewHashMismatch.Get() - before; got != 1 {
		t.Fatalf("mismatch counter advanced by %d, want 1", got)
	}
	if GlobalCodeAnalysisCache.Size() != 0 {
		t.Fatal("a bitmap was cached under the mismatched hash")
	}
	// B then caches its own, fingerprinted bitmap.
	if c := newBitmapContract(guardCodeB, hashB); c.isCode(1) || !c.isCode(6) {
		t.Fatal("B's bitmap is wrong")
	}
	if e := GlobalCodeAnalysisCache.entry(hashB); e == nil || !e.hasFP {
		t.Fatalf("B's bitmap not cached with a fingerprint: %+v", e)
	}
}

// An entry stored through the exported Put has no fingerprint; the hit paths
// ignore it, rebuild from the code and replace it.
func TestUnfingerprintedEntryIsNotServed(t *testing.T) {
	saved := GlobalCodeAnalysisCache
	GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)
	defer func() { GlobalCodeAnalysisCache = saved }()

	hashB := crypto.Keccak256Hash(guardCodeB)
	GlobalCodeAnalysisCache.Put(hashB, codeBitmap(jumpdestRun(len(guardCodeB))))
	if c := newBitmapContract(guardCodeB, hashB); c.isCode(1) || !c.isCode(6) {
		t.Fatal("isCode served an unfingerprinted entry")
	}
	if e := GlobalCodeAnalysisCache.entry(hashB); e == nil || !e.hasFP || !e.matches(guardCodeB) {
		t.Fatalf("isCode did not replace the unfingerprinted entry: %+v", e)
	}

	GlobalCodeAnalysisCache.Put(hashB, codeBitmap(jumpdestRun(len(guardCodeB))))
	if view := execView(&Contract{Code: guardCodeB, CodeHash: hashB}); view[2] != byte(fusedPush1Jumpi) {
		t.Fatalf("execView with an unfingerprinted entry: view not fused: %x", view)
	}
	if e := GlobalCodeAnalysisCache.entry(hashB); e == nil || !e.hasFP || e.fused == nil {
		t.Fatalf("execView did not replace the unfingerprinted entry: %+v", e)
	}
}

func TestCodeFingerprint(t *testing.T) {
	cases := [][]byte{nil, {1}, {1, 2, 3, 4, 5, 6, 7}, {1, 2, 3, 4, 5, 6, 7, 8}, jumpdestRun(40)}
	for _, code := range cases {
		if fingerprintOf(code) != fingerprintOf(append([]byte(nil), code...)) {
			t.Fatalf("fingerprint of %x is not stable", code)
		}
	}
	if fingerprintOf([]byte{1}) == fingerprintOf([]byte{1, 0}) {
		t.Fatal("length not in the fingerprint")
	}
	long := jumpdestRun(40)
	edited := append([]byte(nil), long...)
	edited[39] = byte(STOP)
	if fingerprintOf(long) == fingerprintOf(edited) {
		t.Fatal("last byte not in the fingerprint")
	}
	if n := testing.AllocsPerRun(100, func() { _ = fingerprintOf(long) }); n != 0 {
		t.Fatalf("fingerprintOf allocates %v times", n)
	}
}

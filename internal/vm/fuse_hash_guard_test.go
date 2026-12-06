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
	poisoned.putFused(hashA, codeBitmap(guardCodeB), fuseCode(guardCodeB, codeBitmap(guardCodeB)))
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

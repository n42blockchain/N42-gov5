package vm

import (
	"testing"

	"github.com/n42blockchain/N42/crypto"
)

// TestFusionOffOnProfile1: on a Profile-1 chain the interpreter never builds
// or runs a fused view; on other chains it does. Both run the same code to
// the same result.
func TestFusionOffOnProfile1(t *testing.T) {
	saved := GlobalCodeAnalysisCache
	defer func() { GlobalCodeAnalysisCache = saved }()

	// PUSH1 1, PUSH1 7, JUMPI (fusable), INVALID, STOP, 7: JUMPDEST,
	// return the word 0x2a.
	code := []byte{
		byte(PUSH1), 1, byte(PUSH1), 7, byte(JUMPI), byte(INVALID), byte(STOP),
		byte(JUMPDEST), byte(PUSH1), 0x2a, byte(PUSH0), byte(MSTORE), byte(PUSH1), 32, byte(PUSH0), byte(RETURN),
	}
	hash := crypto.Keccak256Hash(code)

	for _, profile := range []uint64{0, 1} {
		GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)
		cfg := execHarnessChainConfig()
		cfg.N42Profile = profile
		evm, ibs := newExecHarnessEVM(t, cfg)
		if got := evm.interpreter.(*EVMInterpreter).noFuse; got != (profile == 1) {
			t.Fatalf("profile %d: noFuse = %v", profile, got)
		}
		ret, _, err := execHarnessCall(t, evm, ibs, code, nil, 100_000, nil)
		if err != nil || len(ret) != 32 || ret[31] != 0x2a {
			t.Fatalf("profile %d: ret %x err %v", profile, ret, err)
		}
		entry := GlobalCodeAnalysisCache.entry(hash)
		fused := entry != nil && entry.fused != nil
		if fused != (profile != 1) {
			t.Fatalf("profile %d: fused view cached = %v", profile, fused)
		}
	}
}

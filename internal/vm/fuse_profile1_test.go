package vm

import (
	"bytes"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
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
		if entry == nil {
			t.Fatalf("profile %d: no cache entry", profile)
		}
		if (entry.fused != nil) != (profile != 1) || (entry.plain != nil) != (profile == 1) {
			t.Fatalf("profile %d: fused view cached %v, plain view cached %v", profile, entry.fused != nil, entry.plain != nil)
		}
		if profile == 1 && !bytes.Equal(entry.plain, code) {
			t.Fatalf("profile 1: plain view %x, want the code %x", entry.plain, code)
		}

		// A real 0x0c byte still fails as undefined, from a cached plain view
		// on Profile 1 too (second call: cache hit).
		raw := []byte{byte(PUSH1), 1, 0x0c, byte(STOP)}
		for i := 0; i < 2; i++ {
			if _, _, err := execHarnessCall(t, evm, ibs, raw, nil, 100_000, nil); err == nil {
				t.Fatalf("profile %d: raw 0x0c succeeded", profile)
			}
		}
	}
}

// BenchmarkLoopProfile1 is BenchmarkLoopFused with fusion switched off the
// way a Profile-1 chain switches it off: analysis cache present, plain view.
func BenchmarkLoopProfile1(b *testing.B) {
	saved := GlobalCodeAnalysisCache
	GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)
	defer func() { GlobalCodeAnalysisCache = saved }()
	evm, ibs := benchEVM(b, Config{})
	evm.interpreter.(*EVMInterpreter).noFuse = true
	caller := types.HexToAddress("0x7000000000000000000000000000000000000007")
	target := types.HexToAddress("0x8000000000000000000000000000000000000008")
	ibs.CreateAccount(caller, false)
	ibs.CreateAccount(target, true)
	ibs.SetCode(target, benchLoopCode(10000))
	ibs.PrepareAccessList(caller, nil, ActivePrecompiles(evm.ChainRules()), nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := evm.Call(AccountRef(caller), target, nil, 10_000_000, uint256.NewInt(0), false); err != nil {
			b.Fatal(err)
		}
	}
}

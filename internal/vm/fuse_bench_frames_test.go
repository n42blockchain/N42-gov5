package vm

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// benchCallerCode CALLs inner n times, so every op starts n contract frames
// that each resolve their execution view (a cache hit after the first).
func benchCallerCode(n uint16, inner types.Address) []byte {
	code := []byte{byte(PUSH2), byte(n >> 8), byte(n), byte(JUMPDEST)} // 0, 3
	code = append(code,
		byte(PUSH1), 0, byte(PUSH1), 0, byte(PUSH1), 0, byte(PUSH1), 0, byte(PUSH1), 0, // ret/args/value
		byte(PUSH20))
	code = append(code, inner[:]...)
	code = append(code, byte(GAS), byte(CALL), byte(POP),
		byte(PUSH1), 1, byte(SWAP1), byte(SUB), byte(DUP1), byte(PUSH1), 3, byte(JUMPI), byte(STOP))
	return code
}

func benchCallFrames(b *testing.B, cache *CodeAnalysisCache) {
	saved := GlobalCodeAnalysisCache
	GlobalCodeAnalysisCache = cache
	defer func() { GlobalCodeAnalysisCache = saved }()
	evm, ibs := benchEVM(b, Config{})
	caller := types.HexToAddress("0x7000000000000000000000000000000000000007")
	outer := types.HexToAddress("0x8000000000000000000000000000000000000008")
	inner := types.HexToAddress("0x9000000000000000000000000000000000000009")
	ibs.CreateAccount(caller, false)
	ibs.CreateAccount(outer, true)
	ibs.CreateAccount(inner, true)
	ibs.SetCode(outer, benchCallerCode(200, inner))
	ibs.SetCode(inner, benchLoopCode(4))
	ibs.PrepareAccessList(caller, nil, ActivePrecompiles(evm.ChainRules()), nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := evm.Call(AccountRef(caller), outer, nil, 10_000_000, uint256.NewInt(0), false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCallFramesFused(b *testing.B) { benchCallFrames(b, NewCodeAnalysisCache(16)) }
func BenchmarkCallFramesPlain(b *testing.B) { benchCallFrames(b, nil) }

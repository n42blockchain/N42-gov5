package vm

import (
	"encoding/hex"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// erc20BenchRuntime is the runtime part of cmd/stresstest's solc-style
// ERC-20 (selector dispatch, transfer, balanceOf).
const erc20BenchRuntime = "608060405234801561001057600080fd5b506004361061003657" +
	"60003560e01c8063a9059cbb1461003b57806370a082311461006b575b600080fd5b" +
	"61005560048036036040811015610051576000" +
	"80fd5b50604435906001600160a01b03602435166100a1565b604080519115158252519081" +
	"900360200190f35b" +
	"61008f60048036036020811015610081576000" +
	"80fd5b50356001600160a01b03166100ea565b60408051918252519081900360200190f35b" +
	"336000908152602081905260408120805483900390556001600160a01b03831660009081526020819052604090208054820190556001" +
	"92915050565b" +
	"6001600160a01b0316600090815260208190526040902054905600"

// benchERC20Transfer calls transfer(0x99, 1) repeatedly, with the view fused
// or (noFuse) plain as on a Profile-1 chain.
func benchERC20Transfer(b *testing.B, noFuse bool) {
	saved := GlobalCodeAnalysisCache
	GlobalCodeAnalysisCache = NewCodeAnalysisCache(16)
	defer func() { GlobalCodeAnalysisCache = saved }()
	evm, ibs := benchEVM(b, Config{})
	evm.interpreter.(*EVMInterpreter).noFuse = noFuse
	code, _ := hex.DecodeString(erc20BenchRuntime)
	caller := types.HexToAddress("0x7000000000000000000000000000000000000007")
	target := types.HexToAddress("0x8000000000000000000000000000000000000008")
	ibs.CreateAccount(caller, false)
	ibs.CreateAccount(target, true)
	ibs.SetCode(target, code)
	ibs.PrepareAccessList(caller, nil, ActivePrecompiles(evm.ChainRules()), nil)
	input := make([]byte, 68)
	copy(input, []byte{0xa9, 0x05, 0x9c, 0xbb})
	input[35] = 0x99
	input[67] = 1
	ret, _, err := evm.Call(AccountRef(caller), target, input, 1_000_000, uint256.NewInt(0), false)
	if err != nil || len(ret) != 32 || ret[31] != 1 {
		b.Fatalf("ret %x err %v", ret, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := evm.Call(AccountRef(caller), target, input, 1_000_000, uint256.NewInt(0), false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkERC20TransferFused(b *testing.B)    { benchERC20Transfer(b, false) }
func BenchmarkERC20TransferProfile1(b *testing.B) { benchERC20Transfer(b, true) }

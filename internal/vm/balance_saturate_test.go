// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package vm

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// Balance credits saturate at 2^256-1 on every chain (n42-rs / n42-26
// parity): a CALL value transfer and a SELFDESTRUCT beneficiary credit to
// an account at max-1 leave it at max, and reverting the frame restores
// max-1 exactly.

func TestCallValueTransferSaturates(t *testing.T) {
	evm, ibs := newExecHarnessEVM(t, execHarnessChainConfig())
	max := new(uint256.Int).SetAllOne()
	nearMax := new(uint256.Int).SubUint64(max, 1)

	caller := types.HexToAddress("0x00000000000000000000000000000000005a7001")
	recipient := types.HexToAddress("0x00000000000000000000000000000000005a7002")
	ibs.CreateAccount(caller, true)
	ibs.AddBalance(caller, uint256.NewInt(1_000_000))
	ibs.AddBalance(recipient, nearMax)
	ibs.PrepareAccessList(caller, &recipient, ActivePrecompiles(evm.ChainRules()), nil)

	snap := ibs.Snapshot()
	if _, _, err := evm.Call(AccountRef(caller), recipient, nil, 100_000, uint256.NewInt(5), false); err != nil {
		t.Fatalf("call: %v", err)
	}
	if got := ibs.GetBalance(recipient); !got.Eq(max) {
		t.Fatalf("recipient = %s, want 2^256-1", got.Hex())
	}
	if got := ibs.GetBalance(caller).Uint64(); got != 1_000_000-5 {
		t.Fatalf("caller = %d, want %d", got, 1_000_000-5)
	}
	ibs.RevertToSnapshot(snap)
	if got := ibs.GetBalance(recipient); !got.Eq(nearMax) {
		t.Fatalf("recipient after revert = %s, want max-1", got.Hex())
	}
}

func TestSelfdestructBeneficiarySaturates(t *testing.T) {
	evm, ibs := newExecHarnessEVM(t, execHarnessChainConfig())
	max := new(uint256.Int).SetAllOne()
	nearMax := new(uint256.Int).SubUint64(max, 1)

	caller := types.HexToAddress("0x00000000000000000000000000000000005a7003")
	beneficiary := types.HexToAddress("0x00000000000000000000000000000000005a7004")
	ibs.CreateAccount(caller, true)
	ibs.AddBalance(caller, uint256.NewInt(1_000_000))
	ibs.AddBalance(beneficiary, nearMax)
	ibs.PrepareAccessList(caller, nil, ActivePrecompiles(evm.ChainRules()), nil)

	snap := ibs.Snapshot()
	_, created, _, err := evm.create(AccountRef(caller), &codeAndHash{code: selfdestructToCode(beneficiary)}, 500_000, uint256.NewInt(100), types.Address{}, CREATE, false, false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := ibs.GetBalance(created); !got.IsZero() {
		t.Fatalf("destructed contract balance = %s, want 0", got.Hex())
	}
	if got := ibs.GetBalance(beneficiary); !got.Eq(max) {
		t.Fatalf("beneficiary = %s, want 2^256-1", got.Hex())
	}
	ibs.RevertToSnapshot(snap)
	if got := ibs.GetBalance(beneficiary); !got.Eq(nearMax) {
		t.Fatalf("beneficiary after revert = %s, want max-1", got.Hex())
	}
}

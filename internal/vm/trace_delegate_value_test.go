// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package vm

import (
	"slices"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

type enterValues struct {
	vmTRecordingTracer
	got []string
}

func (r *enterValues) CaptureEnter(typ OpCode, _, _ types.Address, _ []byte, _ uint64, value *uint256.Int) {
	v := "none"
	if value != nil {
		v = value.Dec()
	}
	r.got = append(r.got, typ.String()+" "+v)
}

// A tracer is told the value of the calling frame for a DELEGATECALL, through a second one
// too, and none for a STATICCALL.
func TestTracedDelegateCallHasTheFramesValue(t *testing.T) {
	evm, ibs := newExecHarnessEVM(t, execHarnessChainConfig())
	tracer := &enterValues{}
	evm.config.Debug, evm.config.Tracer = true, tracer
	evm.interpreter = NewEVMInterpreter(evm, evm.config)

	call := func(op OpCode, to types.Address) []byte {
		code := []byte{byte(PUSH1), 0, byte(PUSH1), 0, byte(PUSH1), 0, byte(PUSH1), 0, byte(PUSH20)}
		code = append(code, to.Bytes()...)
		return append(code, byte(GAS), byte(op), byte(POP))
	}
	caller, a, b, c := types.Address{0xca}, types.Address{0xa}, types.Address{0xb}, types.Address{0xc}
	for addr, code := range map[types.Address][]byte{
		a: append(call(DELEGATECALL, b), call(STATICCALL, c)...),
		b: call(DELEGATECALL, c),
		c: {byte(STOP)},
	} {
		ibs.CreateAccount(addr, true)
		ibs.SetCode(addr, code)
	}
	ibs.CreateAccount(caller, true)
	ibs.AddBalance(caller, uint256.NewInt(100))
	if _, _, err := evm.Call(AccountRef(caller), a, nil, 1_000_000, uint256.NewInt(7), false); err != nil {
		t.Fatal(err)
	}
	want := []string{"DELEGATECALL 7", "DELEGATECALL 7", "STATICCALL none"}
	if !slices.Equal(tracer.got, want) {
		t.Fatalf("got %v, want %v", tracer.got, want)
	}
}

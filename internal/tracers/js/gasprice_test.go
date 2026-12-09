// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package js

import (
	"fmt"
	"testing"

	"github.com/holiman/uint256"

	common "github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/params"
)

// gasPriceProbe reads ctx.gasPrice in every way a custom tracer may.
const gasPriceProbe = `{
	fault: function() {},
	result: function(ctx) {
		var g = ctx.gasPrice;
		return {
			str: String(g),
			concat: "" + g,
			double: g * 2,
			plus: g + 1,
			cmp: g > 5,
			json: JSON.stringify(g),
			typ: typeof g
		};
	}
}`

func runGasPriceProbe(t *testing.T, price *uint256.Int) string {
	t.Helper()
	tracer, err := newJsTracer(gasPriceProbe, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	env := vm.NewEVM(evmtypes.BlockContext{BlockNumber: 1}, evmtypes.TxContext{GasPrice: price}, &dummyStatedb{}, params.TestChainConfig, vm.Config{Debug: true, Tracer: tracer})
	tracer.CaptureStart(env, common.Address{}, common.Address{}, false, []byte{}, 1000, uint256.NewInt(0))
	tracer.CaptureEnd(nil, 0, nil)
	ret, err := tracer.GetResult()
	if err != nil {
		t.Fatal(err)
	}
	return string(ret)
}

// TestGasPriceJSVisibleValue pins what a custom JS tracer sees in ctx.gasPrice:
// a bigint object (as in go-ethereum) that stringifies as decimal and takes
// part in arithmetic and comparisons like a number. Under holiman/uint256
// v1.2.3 the raw *uint256.Int stringified as 0x hex and, under v1.3 it would
// have stringified as decimal by accident; the explicit conversion makes the
// output independent of the uint256 version.
func TestGasPriceJSVisibleValue(t *testing.T) {
	cases := []struct {
		price *uint256.Int
		want  string
	}{
		{
			uint256.NewInt(1000000000),
			`{"str":"1000000000","concat":"1000000000","double":2000000000,"plus":1000000001,"cmp":true,"json":"\"1000000000\"","typ":"object"}`,
		},
		{
			// Above 2^53: String is exact; "" + g and g * 2 go through valueOf
			// (a float), the same as in go-ethereum.
			uint256.MustFromDecimal("100000000000000000001"),
			`{"str":"100000000000000000001","concat":"100000000000000000000","double":200000000000000000000,"plus":100000000000000000000,"cmp":true,"json":"\"100000000000000000001\"","typ":"object"}`,
		},
		{
			// TxContext without GasPrice: no panic, reads as zero.
			nil,
			`{"str":"0","concat":"0","double":0,"plus":1,"cmp":false,"json":"\"0\"","typ":"object"}`,
		},
	}
	for _, c := range cases {
		if got := runGasPriceProbe(t, c.price); got != c.want {
			t.Errorf("gasPrice %s:\n got %s\nwant %s", fmt.Sprint(c.price), got, c.want)
		}
	}
}

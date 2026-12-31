// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package misc

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/params"
)

// A parent whose gas target is zero and that used gas is refused; every other
// parent gets the base fee it got.
func TestBaseFeeParentWithoutGasTarget(t *testing.T) {
	cfg := &params.ChainConfig{LondonBlock: big.NewInt(0)}
	for _, x := range []struct {
		limit, used uint64
		ok          bool
	}{{0, 0, true}, {1, 0, true}, {0, 1, false}, {1, 21000, false}, {2, 21000, true}, {30_000_000, 21000, true}} {
		parent := &block.Header{Number: uint256.NewInt(1), GasLimit: x.limit, GasUsed: x.used, BaseFee: uint256.NewInt(7)}
		require.Equal(t, x.ok, CheckBaseFeeParent(parent) == nil, "%+v", x)
		if x.ok {
			CalcBaseFee(cfg, parent)
		}
	}
	parent := &block.Header{Number: uint256.NewInt(1), GasLimit: 1, GasUsed: 1}
	require.NoError(t, CheckBaseFeeParent(parent), "no base fee, so none is computed from it")
}

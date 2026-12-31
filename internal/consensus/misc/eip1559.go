// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.
//
// EIP-1559 base fee header verification helpers.
// VerifyEip1559Header enforces the gas limit bound and base fee
// derivation rules introduced in London. Reusable big.Int constants
// bigZero and bigOne keep allocations off the hot verification path
// and make the rounding formula follow the yellowpaper spec exactly.

package misc

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/math"
	"github.com/n42blockchain/N42/params"
)

// bigZero and bigOne are reusable big.Int constants for base fee calculation.
var (
	bigZero = big.NewInt(0)
	bigOne  = big.NewInt(1)
)

// VerifyEip1559Header verifies some header attributes which were changed in EIP-1559,
// - gas limit check
// - basefee check
func VerifyEip1559Header(config *params.ChainConfig, parent, header *block.Header) error {
	if parent == nil {
		return errors.New("parent header is nil")
	}
	parentNumber, err := requireHeaderNumber(parent, "parent header number unavailable")
	if err != nil {
		return err
	}
	if header == nil {
		return errors.New("header is nil")
	}
	// Verify that the gas limit remains within allowed bounds
	parentGasLimit := parent.GasLimit
	if !config.IsLondon(parentNumber) {
		parentGasLimit = parent.GasLimit * params.ElasticityMultiplier
	}
	if err := VerifyGaslimit(parentGasLimit, header.GasLimit); err != nil {
		return err
	}
	// Verify the header is not malformed
	if header.BaseFee == nil {
		return errors.New("header is missing baseFee")
	}
	if err := CheckBaseFeeParent(parent); err != nil {
		return err
	}
	// Verify the baseFee is correct based on the parent header.
	expectedBaseFee := CalcBaseFee(config, parent)
	if header.BaseFee.ToBig().Cmp(expectedBaseFee) != 0 {
		return fmt.Errorf("invalid baseFee: have %s, want %s, parentBaseFee %s, parentGasUsed %d",
			header.BaseFee, expectedBaseFee, parent.BaseFee, parent.GasUsed)
	}
	return nil
}

// CheckBaseFeeParent refuses a parent CalcBaseFee has no answer for: gas used
// above a gas target of zero.
func CheckBaseFeeParent(parent *block.Header) error {
	if parent != nil && parent.BaseFee != nil && parent.GasLimit < params.ElasticityMultiplier && parent.GasUsed > 0 {
		return fmt.Errorf("invalid parent: gasUsed %d with gasLimit %d", parent.GasUsed, parent.GasLimit)
	}
	return nil
}

// CalcBaseFee calculates the basefee of the header. The parent must pass
// CheckBaseFeeParent.
func CalcBaseFee(config *params.ChainConfig, parent *block.Header) *big.Int {
	if parent == nil {
		return new(big.Int).SetUint64(params.InitialBaseFee)
	}
	parentNumber, err := requireHeaderNumber(parent, "")
	if err != nil {
		return new(big.Int).SetUint64(params.InitialBaseFee)
	}
	// If the current block is the first EIP-1559 block, return the InitialBaseFee.
	if !config.IsLondon(parentNumber) {
		return new(big.Int).SetUint64(params.InitialBaseFee)
	}

	// Guard against nil parent BaseFee (should not happen for London+ blocks).
	if parent.BaseFee == nil {
		return new(big.Int).SetUint64(params.InitialBaseFee)
	}

	var (
		parentGasTarget          = parent.GasLimit / params.ElasticityMultiplier
		parentGasTargetBig       = new(big.Int).SetUint64(parentGasTarget)
		baseFeeChangeDenominator = new(big.Int).SetUint64(params.BaseFeeChangeDenominator)
	)
	// If the parent gasUsed is the same as the target, the baseFee remains unchanged.
	if parent.GasUsed == parentGasTarget {
		return new(big.Int).Set(parent.BaseFee.ToBig())
	}
	if parent.GasUsed > parentGasTarget {
		// If the parent block used more gas than its target, the baseFee should increase.
		gasUsedDelta := new(big.Int).SetUint64(parent.GasUsed - parentGasTarget)
		x := new(big.Int).Mul(parent.BaseFee.ToBig(), gasUsedDelta)
		y := x.Div(x, parentGasTargetBig)
		baseFeeDelta := math.BigMax(
			x.Div(y, baseFeeChangeDenominator),
			bigOne,
		)

		return x.Add(parent.BaseFee.ToBig(), baseFeeDelta)
	}

	// The parent block used less gas than its target, the baseFee should decrease.
	gasUsedDelta := new(big.Int).SetUint64(parentGasTarget - parent.GasUsed)
	x := new(big.Int).Mul(parent.BaseFee.ToBig(), gasUsedDelta)
	y := x.Div(x, parentGasTargetBig)
	baseFeeDelta := x.Div(y, baseFeeChangeDenominator)

	return math.BigMax(
		x.Sub(parent.BaseFee.ToBig(), baseFeeDelta),
		bigZero,
	)
}

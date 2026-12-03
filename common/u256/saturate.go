// Copyright 2026 The N42 Authors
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

package u256

import "github.com/holiman/uint256"

// SatAdd sets z = min(x + y, 2^256 - 1) and returns z.
//
// Every balance credit (value transfer, fee, reward, withdrawal, system
// credit) saturates at 2^256 - 1 instead of wrapping, on all chains, matching
// n42-rs and n42-26. Credits are non-negative, so a run of credits summed
// with SatAdd and then credited with SatAdd equals the same credits applied
// one by one: both are min(balance + sum, 2^256 - 1).
//
// The cost over a plain Add is the carry test AddOverflow already computes;
// the SetAllOne branch is never taken outside the saturation case.
func SatAdd(z, x, y *uint256.Int) *uint256.Int {
	if _, overflow := z.AddOverflow(x, y); overflow {
		z.SetAllOne()
	}
	return z
}

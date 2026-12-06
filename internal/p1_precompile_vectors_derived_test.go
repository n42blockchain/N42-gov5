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

package internal

// Derived vectors: edge cases the upstream files do not cover, each built
// from an upstream vector by one mutation and judged by the EIP text alone
// (see testdata/p1precompiles/README.md).

import (
	"bytes"
	"math/big"
)

func p1pcClone(b []byte) []byte { return append([]byte(nil), b...) }

// p1pcDerivedKZG mutates the upstream valid point-evaluation input
// (versioned_hash | z | y | commitment | proof). EIP-4844: wrong length,
// a version byte other than 0x01, a hash that does not match the
// commitment and a wrong claimed value all fail.
func p1pcDerivedKZG(ok p1pcVector) []p1pcVector {
	in := ok.Input
	mut := func(f func(b []byte) []byte) []byte { return f(p1pcClone(in)) }
	return []p1pcVector{
		{Name: "valid (control)", Input: p1pcClone(in), Expected: ok.Expected, Gas: 50000},
		{Name: "empty input", Input: nil, Fail: true},
		{Name: "191 bytes", Input: in[:191], Fail: true},
		{Name: "193 bytes", Input: append(p1pcClone(in), 0), Fail: true},
		{Name: "version byte 0x00", Input: mut(func(b []byte) []byte { b[0] = 0x00; return b }), Fail: true},
		{Name: "version byte 0x02", Input: mut(func(b []byte) []byte { b[0] = 0x02; return b }), Fail: true},
		{Name: "versioned hash mismatch", Input: mut(func(b []byte) []byte { b[31] ^= 0x01; return b }), Fail: true},
		{Name: "wrong claimed y", Input: mut(func(b []byte) []byte { b[95] ^= 0x01; return b }), Fail: true},
		{Name: "proof byte flipped", Input: mut(func(b []byte) []byte { b[191] ^= 0x01; return b }), Fail: true},
	}
}

// p1pcDerivedP256: EIP-7951 returns empty output (success, 6900 gas
// charged) for any input that is not exactly 160 bytes.
func p1pcDerivedP256(upstream []p1pcVector) []p1pcVector {
	var valid p1pcVector
	for _, v := range upstream {
		if len(v.Expected) == 32 && len(v.Input) == 160 {
			valid = v
			break
		}
	}
	// A valid vector whose last byte is 0x00: zero-padding its 159-byte
	// prefix would rebuild the valid input, so only a length check makes
	// the 159-byte call return empty.
	var trailingZero p1pcVector
	for _, v := range upstream {
		if len(v.Expected) == 32 && len(v.Input) == 160 && v.Input[159] == 0 {
			trailingZero = v
			break
		}
	}
	return []p1pcVector{
		{Name: "valid (control)", Input: valid.Input, Expected: valid.Expected, Gas: 6900},
		{Name: "159 bytes of a valid input ending in 0x00", Input: trailingZero.Input[:159], Expected: []byte{}, Gas: 6900},
		{Name: "empty input", Input: nil, Expected: []byte{}, Gas: 6900},
		{Name: "159 bytes", Input: valid.Input[:159], Expected: []byte{}, Gas: 6900},
		{Name: "161 bytes", Input: append(p1pcClone(valid.Input), 0), Expected: []byte{}, Gas: 6900},
		{Name: "r = 0", Input: func() []byte { b := p1pcClone(valid.Input); copy(b[32:64], make([]byte, 32)); return b }(), Expected: []byte{}, Gas: 6900},
		{Name: "public key (0,0)", Input: func() []byte { b := p1pcClone(valid.Input); copy(b[96:160], make([]byte, 64)); return b }(), Expected: []byte{}, Gas: 6900},
	}
}

// p1pcDerivedModexp: EIP-7823 caps each of base/exp/mod length at 1024
// bytes; a larger length makes the call fail. Inputs exactly at the cap run
// and are priced by EIP-7883.
func p1pcDerivedModexp() []p1pcVector {
	fill := func(n int, v byte) []byte { return bytes.Repeat([]byte{v}, n) }
	expOf := func(base, exp, mod []byte) []byte {
		m := new(big.Int).SetBytes(mod)
		out := make([]byte, len(mod))
		if m.Sign() == 0 {
			return out
		}
		return new(big.Int).Exp(new(big.Int).SetBytes(base), new(big.Int).SetBytes(exp), m).FillBytes(out)
	}
	exp1024 := make([]byte, 1024)
	exp1024[1023] = 3
	mod1024 := fill(1024, 0xab)
	cases := []struct {
		name      string
		base, exp []byte
		mod       []byte
		fail      bool
	}{
		{"base 1024 (at cap)", fill(1024, 0xff), []byte{3}, mod1024, false},
		{"mod 1024 (at cap)", []byte{2}, []byte{3}, mod1024, false},
		{"exp 1024 (at cap)", []byte{2}, exp1024, []byte{0x07}, false},
		{"base 1025", fill(1025, 0xff), []byte{3}, []byte{0x07}, true},
		{"exp 1025", []byte{2}, append([]byte{0}, exp1024...), []byte{0x07}, true},
		{"mod 1025", []byte{2}, []byte{3}, fill(1025, 0xab), true},
	}
	var out []p1pcVector
	for _, c := range cases {
		in := p1pcModexpInput(c.base, c.exp, c.mod)
		v := p1pcVector{Name: c.name, Input: in, Fail: c.fail}
		if !c.fail {
			v.Expected, v.Gas = expOf(c.base, c.exp, c.mod), p1pcModexpGas(in)
		}
		out = append(out, v)
	}
	// A length word far above the cap (no data behind it).
	huge := make([]byte, 96)
	huge[0] = 0x80
	out = append(out, p1pcVector{Name: "base length 2^255", Input: huge, Fail: true})
	return out
}

// p1pcDerivedEcrecover: invalid signatures return empty output with 3000
// gas charged (never a failure).
func p1pcDerivedEcrecover(upstream []p1pcVector) []p1pcVector {
	in := upstream[0].Input
	mut := func(f func(b []byte)) []byte { b := p1pcClone(in); f(b); return b }
	secp256k1N, _ := new(big.Int).SetString("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141", 16)
	empty := []byte{}
	return []p1pcVector{
		{Name: "valid (control)", Input: in, Expected: upstream[0].Expected, Gas: 3000},
		{Name: "empty input", Input: nil, Expected: empty, Gas: 3000},
		{Name: "v = 29", Input: mut(func(b []byte) { b[63] = 29 }), Expected: empty, Gas: 3000},
		{Name: "v high byte set", Input: mut(func(b []byte) { b[32] = 1 }), Expected: empty, Gas: 3000},
		{Name: "r = 0", Input: mut(func(b []byte) { copy(b[64:96], make([]byte, 32)) }), Expected: empty, Gas: 3000},
		{Name: "s = n", Input: mut(func(b []byte) { secp256k1N.FillBytes(b[96:128]) }), Expected: empty, Gas: 3000},
	}
}

// p1pcDerivedBN254: EIP-196/197 points that are not on the curve, or
// coordinates not below the field modulus, fail; a pairing input that is
// not a multiple of 192 bytes fails; an empty pairing input succeeds with 1
// at the Istanbul base price.
func p1pcDerivedBN254(pairing []p1pcVector) []p1pcSuite {
	word := func(n int64) []byte { return big.NewInt(n).FillBytes(make([]byte, 32)) }
	fieldP, _ := new(big.Int).SetString("30644e72e131a029b85045b68181585d97816a916871ca8d3c208c16d87cfd47", 16)
	pw := fieldP.FillBytes(make([]byte, 32))
	g1 := append(word(1), word(2)...)
	bad := append(word(1), word(3)...)
	one := word(1)

	var pairIn []byte
	for _, v := range pairing {
		if len(v.Input) >= 192 && len(v.Input)%192 == 0 {
			pairIn = v.Input
			break
		}
	}
	pairBadG1 := p1pcClone(pairIn)
	pairBadG1[63] ^= 0x01 // G1 y + 1: off the curve

	return []p1pcSuite{
		{name: "derived/bn256Add", addr: p1pcAddr(0x06), vectors: []p1pcVector{
			{Name: "G + G (control)", Input: append(p1pcClone(g1), g1...), Expected: mustBN254Double(), Gas: 150},
			{Name: "point not on curve", Input: append(p1pcClone(g1), bad...), Fail: true},
			{Name: "x = field modulus", Input: append(append(p1pcClone(pw), word(2)...), g1...), Fail: true},
		}},
		{name: "derived/bn256ScalarMul", addr: p1pcAddr(0x07), vectors: []p1pcVector{
			{Name: "G * 1 (control)", Input: append(p1pcClone(g1), one...), Expected: g1, Gas: 6000},
			{Name: "point not on curve", Input: append(p1pcClone(bad), word(2)...), Fail: true},
			{Name: "y = field modulus", Input: append(append(word(1), pw...), word(2)...), Fail: true},
		}},
		{name: "derived/bn256Pairing", addr: p1pcAddr(0x08), vectors: []p1pcVector{
			{Name: "empty input", Input: nil, Expected: one, Gas: 45000},
			{Name: "191 bytes", Input: pairIn[:191], Fail: true},
			{Name: "193 bytes", Input: append(p1pcClone(pairIn[:192]), 0), Fail: true},
			{Name: "G1 not on curve", Input: pairBadG1, Fail: true},
		}},
	}
}

// mustBN254Double is 2*G on alt_bn128 (G = (1,2)), the EIP-196 example.
func mustBN254Double() []byte {
	x, _ := new(big.Int).SetString("030644e72e131a029b85045b68181585d97816a916871ca8d3c208c16d87cfd3", 16)
	y, _ := new(big.Int).SetString("15ed738c0e0a7c92e7845f96b2ae9c0a68a6a449e3538fc7ff3ebf7a5a18a2c4", 16)
	return append(x.FillBytes(make([]byte, 32)), y.FillBytes(make([]byte, 32))...)
}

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
// EIP-2537 BLS12-381 precompiles: G1/G2 add and multi-exp, pairing check
// and field-to-curve mapping. decodePointG1Gnark and
// decodePointG2Gnark parse encoded points and reject those outside
// the correct prime-order subgroup. bls12381MultiExpGas implements the
// discount table for multi-scalar multiplication gas. Errors cover
// invalid input length, bad field element encodings, and subgroup
// failures.

package vm

import (
	"errors"
	"math/big"

	"github.com/consensys/gnark-crypto/ecc"
	gnarkbls12381 "github.com/consensys/gnark-crypto/ecc/bls12-381"
	"github.com/consensys/gnark-crypto/ecc/bls12-381/fp"
	"github.com/consensys/gnark-crypto/ecc/bls12-381/fr"

	"github.com/n42blockchain/N42/crypto/bls12381"
	"github.com/n42blockchain/N42/params"
)

var (
	errBLS12381InvalidInputLength          = errors.New("invalid input length")
	errBLS12381InvalidFieldElementTopBytes = errors.New("invalid field element top bytes")
	errBLS12381PointNotOnCurve             = errors.New("point is not on curve")
	errBLS12381G1PointSubgroup             = errors.New("g1 point is not on correct subgroup")
	errBLS12381G2PointSubgroup             = errors.New("g2 point is not on correct subgroup")
)

// bls12381FewPairs: below so many pairs the products are computed one by one, which is
// faster there.
const bls12381FewPairs = 5

func bls12381MultiExpGas(inputLen, pairSize int, mulGas uint64, discounts []uint64) uint64 {
	k := inputLen / pairSize
	if k == 0 {
		return 0
	}

	discountIndex := k
	if discountIndex >= len(discounts) {
		discountIndex = len(discounts) - 1
	}
	return (uint64(k) * mulGas * discounts[discountIndex]) / 1000
}

// bls12381G1Add implements EIP-2537 G1Add precompile.
type bls12381G1Add struct{}

func (c *bls12381G1Add) RequiredGas(input []byte) uint64 {
	return params.Bls12381G1AddGas
}

func (c *bls12381G1Add) Run(input []byte) ([]byte, error) {
	if len(input) != 256 {
		return nil, errBLS12381InvalidInputLength
	}
	g := bls12381.NewG1()
	p0, err := g.DecodePoint(input[:128])
	if err != nil {
		return nil, err
	}
	p1, err := g.DecodePoint(input[128:])
	if err != nil {
		return nil, err
	}

	r := g.New()
	g.Add(r, p0, p1)
	return g.EncodePoint(r), nil
}

// bls12381G1Mul implements EIP-2537 G1Mul precompile.
type bls12381G1Mul struct{}

func (c *bls12381G1Mul) RequiredGas(input []byte) uint64 {
	return params.Bls12381G1MulGas
}

func (c *bls12381G1Mul) Run(input []byte) ([]byte, error) {
	if len(input) != 160 {
		return nil, errBLS12381InvalidInputLength
	}
	return (&bls12381G1MultiExp{}).Run(input)
}

// bls12381G1MultiExp implements EIP-2537 G1MultiExp precompile.
type bls12381G1MultiExp struct{}

func (c *bls12381G1MultiExp) RequiredGas(input []byte) uint64 {
	return bls12381MultiExpGas(len(input), 160, params.Bls12381G1MulGas, params.Bls12381G1MultiExpDiscountTable[:])
}

func (c *bls12381G1MultiExp) Run(input []byte) ([]byte, error) {
	k := len(input) / 160
	if len(input) == 0 || len(input)%160 != 0 {
		return nil, errBLS12381InvalidInputLength
	}

	points := make([]gnarkbls12381.G1Affine, k)
	scalars := make([]fr.Element, k) // reduced, the points have this order
	for i := range points {
		in := input[160*i : 160*(i+1)]
		if err := decodePointG1Gnark(&points[i], in[:128]); err != nil {
			return nil, err
		}
		scalars[i].SetBytes(in[128:])
	}

	var r gnarkbls12381.G1Jac
	if k < bls12381FewPairs {
		var e big.Int
		for i := range points {
			var p gnarkbls12381.G1Jac
			p.FromAffine(&points[i])
			r.AddAssign(p.ScalarMultiplication(&p, scalars[i].BigInt(&e)))
		}
	} else if _, err := r.MultiExp(points, scalars, ecc.MultiExpConfig{NbTasks: 1}); err != nil {
		return nil, err
	}
	var a gnarkbls12381.G1Affine
	return encodePointG1Gnark(a.FromJacobian(&r)), nil
}

// bls12381G2Add implements EIP-2537 G2Add precompile.
type bls12381G2Add struct{}

func (c *bls12381G2Add) RequiredGas(input []byte) uint64 {
	return params.Bls12381G2AddGas
}

func (c *bls12381G2Add) Run(input []byte) ([]byte, error) {
	if len(input) != 512 {
		return nil, errBLS12381InvalidInputLength
	}
	g := bls12381.NewG2()
	r := g.New()
	p0, err := g.DecodePoint(input[:256])
	if err != nil {
		return nil, err
	}
	p1, err := g.DecodePoint(input[256:])
	if err != nil {
		return nil, err
	}

	g.Add(r, p0, p1)
	return g.EncodePoint(r), nil
}

// bls12381G2Mul implements EIP-2537 G2Mul precompile.
type bls12381G2Mul struct{}

func (c *bls12381G2Mul) RequiredGas(input []byte) uint64 {
	return params.Bls12381G2MulGas
}

func (c *bls12381G2Mul) Run(input []byte) ([]byte, error) {
	if len(input) != 288 {
		return nil, errBLS12381InvalidInputLength
	}
	return (&bls12381G2MultiExp{}).Run(input)
}

// bls12381G2MultiExp implements EIP-2537 G2MultiExp precompile.
type bls12381G2MultiExp struct{}

func (c *bls12381G2MultiExp) RequiredGas(input []byte) uint64 {
	return bls12381MultiExpGas(len(input), 288, params.Bls12381G2MulGas, params.Bls12381G2MultiExpDiscountTable[:])
}

func (c *bls12381G2MultiExp) Run(input []byte) ([]byte, error) {
	k := len(input) / 288
	if len(input) == 0 || len(input)%288 != 0 {
		return nil, errBLS12381InvalidInputLength
	}

	points := make([]gnarkbls12381.G2Affine, k)
	scalars := make([]fr.Element, k) // reduced, the points have this order
	for i := range points {
		in := input[288*i : 288*(i+1)]
		if err := decodePointG2Gnark(&points[i], in[:256]); err != nil {
			return nil, err
		}
		scalars[i].SetBytes(in[256:])
	}

	var r gnarkbls12381.G2Jac
	if k < bls12381FewPairs {
		var e big.Int
		for i := range points {
			var p gnarkbls12381.G2Jac
			p.FromAffine(&points[i])
			r.AddAssign(p.ScalarMultiplication(&p, scalars[i].BigInt(&e)))
		}
	} else if _, err := r.MultiExp(points, scalars, ecc.MultiExpConfig{NbTasks: 1}); err != nil {
		return nil, err
	}
	var a gnarkbls12381.G2Affine
	return encodePointG2Gnark(a.FromJacobian(&r)), nil
}

// bls12381Pairing implements EIP-2537 Pairing precompile.
type bls12381Pairing struct{}

func (c *bls12381Pairing) RequiredGas(input []byte) uint64 {
	return params.Bls12381PairingBaseGas + uint64(len(input)/384)*params.Bls12381PairingPerPairGas
}

func (c *bls12381Pairing) Run(input []byte) ([]byte, error) {
	k := len(input) / 384
	if len(input) == 0 || len(input)%384 != 0 {
		return nil, errBLS12381InvalidInputLength
	}

	e := bls12381.NewPairingEngine()
	g1, g2 := e.G1, e.G2
	for i := 0; i < k; i++ {
		off := 384 * i
		t0, t1, t2 := off, off+128, off+384
		p1, err := g1.DecodePoint(input[t0:t1])
		if err != nil {
			return nil, err
		}
		p2, err := g2.DecodePoint(input[t1:t2])
		if err != nil {
			return nil, err
		}
		if !g1.InCorrectSubgroup(p1) {
			return nil, errBLS12381G1PointSubgroup
		}
		if !g2.InCorrectSubgroup(p2) {
			return nil, errBLS12381G2PointSubgroup
		}
		e.AddPair(p1, p2)
	}

	out := make([]byte, 32)
	if e.Check() {
		out[31] = 1
	}
	return out, nil
}

// bls12381MapG1 implements EIP-2537 MapG1 precompile.
type bls12381MapG1 struct{}

func (c *bls12381MapG1) RequiredGas(input []byte) uint64 {
	return params.Bls12381MapG1Gas
}

func (c *bls12381MapG1) Run(input []byte) ([]byte, error) {
	if len(input) != 64 {
		return nil, errBLS12381InvalidInputLength
	}
	fe, err := decodeBLS12381FieldElementGnark(input)
	if err != nil {
		return nil, err
	}
	r := gnarkbls12381.MapToG1(fe)
	return encodePointG1Gnark(&r), nil
}

// bls12381MapG2 implements EIP-2537 MapG2 precompile.
type bls12381MapG2 struct{}

func (c *bls12381MapG2) RequiredGas(input []byte) uint64 {
	return params.Bls12381MapG2Gas
}

func (c *bls12381MapG2) Run(input []byte) ([]byte, error) {
	if len(input) != 128 {
		return nil, errBLS12381InvalidInputLength
	}
	c0, err := decodeBLS12381FieldElementGnark(input[:64])
	if err != nil {
		return nil, err
	}
	c1, err := decodeBLS12381FieldElementGnark(input[64:])
	if err != nil {
		return nil, err
	}
	fe := gnarkbls12381.E2{A0: c0, A1: c1}
	r := gnarkbls12381.MapToG2(fe)
	return encodePointG2Gnark(&r), nil
}

func decodeBLS12381FieldElementGnark(in []byte) (fp.Element, error) {
	if len(in) != 64 {
		return fp.Element{}, errors.New("invalid field element length")
	}
	for i := 0; i < 16; i++ {
		if in[i] != byte(0x00) {
			return fp.Element{}, errBLS12381InvalidFieldElementTopBytes
		}
	}
	var res [48]byte
	copy(res[:], in[16:])
	return fp.BigEndian.Element(&res)
}

// decodePointG1Gnark reads a point of the subgroup.
func decodePointG1Gnark(p *gnarkbls12381.G1Affine, in []byte) (err error) {
	if p.X, err = decodeBLS12381FieldElementGnark(in[:64]); err != nil {
		return err
	}
	if p.Y, err = decodeBLS12381FieldElementGnark(in[64:]); err != nil {
		return err
	}
	if !p.IsOnCurve() {
		return errBLS12381PointNotOnCurve
	}
	if !p.IsInSubGroup() {
		return errBLS12381G1PointSubgroup
	}
	return nil
}

// decodePointG2Gnark reads a point of the subgroup.
func decodePointG2Gnark(p *gnarkbls12381.G2Affine, in []byte) (err error) {
	for i, e := range []*fp.Element{&p.X.A0, &p.X.A1, &p.Y.A0, &p.Y.A1} {
		if *e, err = decodeBLS12381FieldElementGnark(in[64*i : 64*(i+1)]); err != nil {
			return err
		}
	}
	if !p.IsOnCurve() {
		return errBLS12381PointNotOnCurve
	}
	if !p.IsInSubGroup() {
		return errBLS12381G2PointSubgroup
	}
	return nil
}

func encodePointG1Gnark(p *gnarkbls12381.G1Affine) []byte {
	out := make([]byte, 128)
	fp.BigEndian.PutElement((*[fp.Bytes]byte)(out[16:64]), p.X)
	fp.BigEndian.PutElement((*[fp.Bytes]byte)(out[80:128]), p.Y)
	return out
}

func encodePointG2Gnark(p *gnarkbls12381.G2Affine) []byte {
	out := make([]byte, 256)
	fp.BigEndian.PutElement((*[fp.Bytes]byte)(out[16:64]), p.X.A0)
	fp.BigEndian.PutElement((*[fp.Bytes]byte)(out[80:128]), p.X.A1)
	fp.BigEndian.PutElement((*[fp.Bytes]byte)(out[144:192]), p.Y.A0)
	fp.BigEndian.PutElement((*[fp.Bytes]byte)(out[208:256]), p.Y.A1)
	return out
}

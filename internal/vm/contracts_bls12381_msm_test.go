package vm

import (
	"bytes"
	"fmt"
	"math/big"
	"math/rand"
	"testing"

	"github.com/n42blockchain/N42/crypto/bls12381"
)

// msmReference computes the sums with the other library in the tree.
func msmReference(t *testing.T, input []byte, pt int) []byte {
	size := pt + 32
	if pt == 128 {
		g := bls12381.NewG1()
		sum := g.New()
		for ; len(input) > 0; input = input[size:] {
			p, err := g.DecodePoint(input[:pt])
			if err != nil {
				t.Fatal(err)
			}
			g.Add(sum, sum, g.MulScalar(g.New(), p, new(big.Int).SetBytes(input[pt:size])))
		}
		return g.EncodePoint(sum)
	}
	g := bls12381.NewG2()
	sum := g.New()
	for ; len(input) > 0; input = input[size:] {
		p, err := g.DecodePoint(input[:pt])
		if err != nil {
			t.Fatal(err)
		}
		g.Add(sum, sum, g.MulScalar(g.New(), p, new(big.Int).SetBytes(input[pt:size])))
	}
	return g.EncodePoint(sum)
}

// The multiplications give the same points as another library, for random pairs mixed with
// the point at infinity, equal and opposite points, and scalars of 0, 1, about the order
// of the group and up to 2^256-1.
func TestBLS12381MultiExpAgainstReference(t *testing.T) {
	rnd := rand.New(rand.NewSource(2537))
	g1, g2 := bls12381.NewG1(), bls12381.NewG2()
	order := g1.Q()
	top := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	edge := []*big.Int{new(big.Int), big.NewInt(1), big.NewInt(2), top, new(big.Int).Lsh(big.NewInt(1), 255)}
	for d := int64(-2); d <= 2; d++ {
		edge = append(edge, new(big.Int).Add(order, big.NewInt(d)), new(big.Int).Add(new(big.Int).Lsh(order, 1), big.NewInt(d)))
	}
	scalar := func() *big.Int {
		if rnd.Intn(3) == 0 {
			return edge[rnd.Intn(len(edge))]
		}
		return new(big.Int).Rsh(new(big.Int).Rand(rnd, top), uint(rnd.Intn(4)*rnd.Intn(64)))
	}
	for _, c := range []struct {
		name     string
		pt       int
		mul, msm PrecompiledContract
		point    func(k *big.Int) []byte
	}{
		{"G1", 128, &bls12381G1Mul{}, &bls12381G1MultiExp{}, func(k *big.Int) []byte { return g1.EncodePoint(g1.MulScalar(g1.New(), g1.One(), k)) }},
		{"G2", 256, &bls12381G2Mul{}, &bls12381G2MultiExp{}, func(k *big.Int) []byte { return g2.EncodePoint(g2.MulScalar(g2.New(), g2.One(), k)) }},
	} {
		var points [][]byte
		for i := range 24 {
			k := new(big.Int).Rand(rnd, order)
			if i%6 == 0 {
				k.SetInt64(int64(i / 6)) // infinity and small multiples
			}
			points = append(points, c.point(k), c.point(k.Sub(order, k))) // and the opposite
		}
		pair := func(p []byte, k *big.Int) []byte { return append(bytes.Clone(p), k.FillBytes(make([]byte, 32))...) }
		same := func(name string, in []byte) {
			t.Helper()
			want := msmReference(t, in, c.pt)
			got, err := c.msm.Run(in)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%s %s: %x, %v, not %x", c.name, name, got, err, want)
			}
			if len(in) == c.pt+32 {
				if got, err = c.mul.Run(in); err != nil || !bytes.Equal(got, want) {
					t.Fatalf("%s %s, one multiplication: %x, %v, not %x", c.name, name, got, err, want)
				}
			}
		}
		for _, k := range edge {
			for i, p := range points[:14] {
				same(fmt.Sprintf("point %d by %x", i, k), pair(p, k))
			}
			for _, n := range []int{2, 4, 5, 40} { // P*k - P*k and the like, all the same scalar
				var in []byte
				for i := range n {
					in = append(in, pair(points[2+i%2], k)...)
				}
				same(fmt.Sprintf("%d opposite points by %x", n, k), in)
			}
		}
		for n := range 150 {
			var in []byte
			size := 1 + rnd.Intn(8)
			if n%25 == 0 {
				size = 64 + rnd.Intn(80)
			}
			for range size {
				in = append(in, pair(points[rnd.Intn(len(points))], scalar())...)
			}
			same(fmt.Sprintf("random %d of %d pairs", n, size), in)
		}
	}
}

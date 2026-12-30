//go:build n42el

package das

import (
	"testing"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
)

func TestVerifyColumns(t *testing.T) {
	cfg := &clparams.MainnetBeaconConfig
	if clparams.GetBeaconConfig() == nil {
		clparams.InitGlobalStaticConfig(cfg, &clparams.CaplinConfig{})
	}
	for _, v := range []clparams.StateVersion{clparams.FuluVersion, clparams.GloasVersion} {
		b := cltypes.NewSignedBeaconBlock(cfg, v)
		b.Block.Slot = 7
		// The zero blob has the point at infinity as both commitment and cell proof.
		commitment := &cltypes.KZGCommitment{0xc0}
		b.GetBlobKzgCommitments().Append(commitment)
		root, err := b.Block.HashSSZ()
		if err != nil {
			t.Fatal(err)
		}
		x := cltypes.NewDataColumnSidecarWithVersion(v)
		x.Index = 3
		x.Column.Append(new(cltypes.Cell))
		x.KzgProofs.Append(&cltypes.KZGProof{0xc0})
		if v == clparams.FuluVersion {
			x.SignedBlockHeader = b.SignedBeaconBlockHeader()
			x.KzgCommitments.Append(commitment)
			proof, err := b.Block.Body.KzgCommitmentsInclusionProof()
			if err != nil {
				t.Fatal(err)
			}
			for i, h := range proof {
				x.KzgCommitmentsInclusionProof.Set(i, h)
			}
		} else {
			x.Slot = b.Block.Slot
			x.BeaconBlockRoot = root
		}
		check := func(want bool, cols ...*cltypes.DataColumnSidecar) {
			t.Helper()
			err := verifyColumns(b, root, []uint64{3}, cols)
			if (err == nil) != want {
				t.Fatalf("%v: want valid=%t, got %v", v, want, err)
			}
		}
		check(true, x)
		check(false, x, x)
		x.Index++
		check(false, x)
		x.Index--
		x.KzgProofs.Get(0)[0] ^= 1
		check(false, x)
		x.KzgProofs.Get(0)[0] ^= 1
		if v == clparams.FuluVersion {
			x.SignedBlockHeader.Signature[0]++
			check(false, x)
			x.SignedBlockHeader.Signature[0]--
			x.KzgCommitmentsInclusionProof.Set(0, [32]byte{42})
			check(false, x)
		} else {
			x.Slot++
			check(false, x)
			x.Slot--
			x.BeaconBlockRoot[0]++
			check(false, x)
		}
	}
}

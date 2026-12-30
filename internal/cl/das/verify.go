//go:build n42el

package das

import (
	"errors"
	"slices"

	"github.com/n42blockchain/N42/crypto/kzg"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/utils"
)

// verifyColumns accepts a subset: different peers may custody different columns.
// Only the caller decides when the full sample has arrived.
func verifyColumns(b *cltypes.SignedBeaconBlock, root common.Hash, want []uint64, cols []*cltypes.DataColumnSidecar) error {
	commitments := b.GetBlobKzgCommitments()
	if len(cols) == 0 || len(cols) > len(want) || commitments == nil || commitments.Len() == 0 {
		return errors.New("unexpected column count")
	}
	var cs []kzg.Commitment
	var indices []uint64
	var cells []*kzg.Cell
	var proofs []kzg.Proof
	var seen [kzg.CellsPerExtBlob]bool
	for _, x := range cols {
		if x == nil || x.Version() != b.Version() || x.Index >= uint64(len(seen)) || seen[x.Index] || !slices.Contains(want, x.Index) || x.Column == nil || x.KzgProofs == nil || x.Column.Len() != commitments.Len() || x.KzgProofs.Len() != commitments.Len() {
			return errors.New("invalid column shape or index")
		}
		seen[x.Index] = true
		if b.Version() >= clparams.GloasVersion {
			if x.BeaconBlockRoot != root || x.Slot != b.Block.Slot {
				return errors.New("column root or slot mismatch")
			}
		} else {
			h := x.SignedBlockHeader
			if h == nil || h.Header == nil || h.Signature != b.Signature || x.KzgCommitments == nil || x.KzgCommitments.Len() != commitments.Len() || x.KzgCommitmentsInclusionProof == nil {
				return errors.New("invalid column header")
			}
			r, err := h.Header.HashSSZ()
			if err != nil || r != root {
				return errors.New("column header root mismatch")
			}
			var proof [cltypes.KzgCommitmentsInclusionProofDepth]common.Hash
			for i := range proof {
				proof[i] = x.KzgCommitmentsInclusionProof.Get(i)
			}
			leaf, err := x.KzgCommitments.HashSSZ()
			if err != nil || !utils.IsValidMerkleBranch(leaf, proof[:], uint64(len(proof)), 11, h.Header.BodyRoot) {
				return errors.New("invalid column inclusion proof")
			}
		}
		for j := range commitments.Len() {
			cs = append(cs, kzg.Commitment(*commitments.Get(j)))
			indices = append(indices, x.Index)
			cells = append(cells, (*kzg.Cell)(x.Column.Get(j)))
			proofs = append(proofs, kzg.Proof(*x.KzgProofs.Get(j)))
		}
	}
	k, err := kzg.GetPeerDASContext()
	if err != nil {
		return err
	}
	return k.VerifyCellKZGProofBatch(cs, indices, cells, proofs)
}

//go:build n42el

package spectest

import (
	"encoding/binary"

	"github.com/n42blockchain/N42/crypto/kzg"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/fork"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2"
	"github.com/n42blockchain/N42/internal/cl/utils"
)

type columnKey struct {
	root                  common.Hash
	slot, proposer, index uint64
}
type headerCache map[common.Hash]*cltypes.PartialDataColumnHeader

func (c vector) columnGossip() (string, string) {
	var meta gossipMeta
	c.yaml("meta", &meta)
	g := c.gossipChain(meta)
	seen := make(map[columnKey]bool)
	headers := make(headerCache)
	for _, h := range meta.Headers {
		x := cltypes.NewPartialDataColumnHeader(c.v)
		c.decode(x, c.ssz(h.Header))
		headers[common.HexToHash(h.Root)] = x
	}
	if len(meta.Messages) == 0 {
		return "fail", "missing messages"
	}
	for i, msg := range meta.Messages {
		var result string
		if c.handler == "gossip_data_column_sidecar" {
			x := cltypes.NewDataColumnSidecarWithVersion(c.v)
			c.decode(x, c.ssz(msg.Message))
			result = g.column(x, msg, seen)
		} else {
			x := cltypes.NewPartialDataColumnSidecar(c.v)
			c.decode(x, c.ssz(msg.Message))
			result = g.partial(x, msg, c.ssz(msg.Group), headers)
		}
		if result != msg.Expected {
			return "fail", gossipResultError(i, msg, result).Error()
		}
	}
	return "pass", ""
}

func (g *gossipChain) headerResult(h *cltypes.PartialDataColumnHeader, now uint64) string {
	signed := h.SignedBlockHeader
	b := signed.Header
	cfg := g.head.BeaconConfig()
	epoch := b.Slot / cfg.SlotsPerEpoch
	if h.KzgCommitments.Len() == 0 || uint64(h.KzgCommitments.Len()) > cfg.GetBlobParameters(epoch).MaxBlobsPerBlock {
		return "reject"
	}
	latest, _ := gossipCurrentSlot(g.head, now+500)
	finalized := g.finalized.Epoch * cfg.SlotsPerEpoch
	parent, ok := g.nodes[b.ParentRoot]
	if b.Slot > latest || b.Slot <= finalized || !ok {
		return "ignore"
	}
	if parent.post == nil || b.ProposerIndex >= uint64(g.head.ValidatorLength()) {
		return "reject"
	}
	key := must(g.head.ValidatorPublicKey(int(b.ProposerIndex)))
	root := must(fork.ComputeSigningRoot(b, must(gossipDomain(g.head, cfg.DomainBeaconProposer, epoch))))
	if !gossipSignatureValid(signed.Signature[:], root[:], key[:]) || b.Slot <= parent.block.Slot || g.ancestor(b.ParentRoot, finalized) != g.finalized.Root {
		return "reject"
	}
	var proof [cltypes.KzgCommitmentsInclusionProofDepth]common.Hash
	for i := range proof {
		proof[i] = h.KzgCommitmentsInclusionProof.Get(i)
	}
	if !utils.IsValidMerkleBranch(must(h.KzgCommitments.HashSSZ()), proof[:], uint64(len(proof)), 11, b.BodyRoot) {
		return "reject"
	}
	s := must(parent.post.Copy())
	if err := (&eth2.Impl{}).ProcessSlots(s, b.Slot); err != nil {
		panic(err)
	}
	if b.ProposerIndex != must(s.GetBeaconProposerIndex()) {
		return "reject"
	}
	return "valid"
}
func (g *gossipChain) column(x *cltypes.DataColumnSidecar, msg gossipMessage, seen map[columnKey]bool) string {
	cfg := g.head.BeaconConfig()
	key := columnKey{root: x.BeaconBlockRoot, index: x.Index}
	if x.SignedBlockHeader != nil {
		h := x.SignedBlockHeader.Header
		key.slot, key.proposer = h.Slot, h.ProposerIndex
	}
	if seen[key] {
		return "ignore"
	}
	if x.Index >= cfg.NumberOfColumns || x.Index%cfg.DataColumnSidecarSubnetCount != msg.SubnetID {
		return "reject"
	}
	commitments := x.KzgCommitments
	if x.SignedBlockHeader != nil {
		if x.Column.Len() != commitments.Len() || x.Column.Len() != x.KzgProofs.Len() {
			return "reject"
		}
		h := &cltypes.PartialDataColumnHeader{SignedBlockHeader: x.SignedBlockHeader, KzgCommitments: commitments, KzgCommitmentsInclusionProof: x.KzgCommitmentsInclusionProof}
		if result := g.headerResult(h, msg.CurrentTimeMS); result != "valid" {
			return result
		}
	} else {
		latest, _ := gossipCurrentSlot(g.head, msg.CurrentTimeMS+500)
		n, ok := g.nodes[x.BeaconBlockRoot]
		if x.Slot > latest || !ok {
			return "ignore"
		}
		if n.post == nil || n.block.Slot != x.Slot {
			return "reject"
		}
		commitments = n.block.Body.GetBlobKzgCommitments()
	}
	if !validCells(x.Index, commitments, x.Column, x.KzgProofs, nil) {
		return "reject"
	}
	seen[key] = true
	return "valid"
}

func (g *gossipChain) partial(x *cltypes.PartialDataColumnSidecar, msg gossipMessage, id []byte, headers headerCache) string {
	root := common.Hash(id[:32])
	bits := x.CellsPresentBitmap
	count := 0
	for i := 0; i < bits.Bits(); i++ {
		if bits.GetBitAt(i) {
			count++
		}
	}
	hasHeader := x.Header != nil && x.Header.Len() == 1
	if !hasHeader && count == 0 || count != x.PartialColumn.Len() || count != x.KzgProofs.Len() {
		return "reject"
	}
	var commitments *solid.ListSSZ[*cltypes.KZGCommitment]
	if x.Version() >= clparams.GloasVersion {
		n, ok := g.nodes[root]
		if !ok {
			return "ignore"
		}
		if n.post == nil || n.block.Slot != binary.LittleEndian.Uint64(id[32:]) {
			return "reject"
		}
		commitments = n.block.Body.GetBlobKzgCommitments()
	} else {
		if hasHeader {
			h := x.Header.Get(0)
			if prior := headers[root]; prior != nil && must(prior.HashSSZ()) != must(h.HashSSZ()) {
				return "reject"
			}
			if must(h.SignedBlockHeader.Header.HashSSZ()) != root {
				return "reject"
			}
			if result := g.headerResult(h, msg.CurrentTimeMS); result != "valid" {
				return result
			}
			headers[root] = h
		}
		if count == 0 {
			return "valid"
		}
		h := headers[root]
		if h == nil {
			return "ignore"
		}
		slot := h.SignedBlockHeader.Header.Slot
		latest, _ := gossipCurrentSlot(g.head, msg.CurrentTimeMS+500)
		if slot > latest || slot <= g.finalized.Epoch*g.head.BeaconConfig().SlotsPerEpoch {
			return "ignore"
		}
		commitments = h.KzgCommitments
	}
	if bits.Bits() != commitments.Len() || !validCells(msg.Column, commitments, x.PartialColumn, x.KzgProofs, bits) {
		return "reject"
	}
	return "valid"
}

func validCells(index uint64, commitments *solid.ListSSZ[*cltypes.KZGCommitment], cells *solid.ListSSZ[*cltypes.Cell], proofs *solid.ListSSZ[*cltypes.KZGProof], bits *solid.BitList) bool {
	var selected []kzg.Commitment
	for i := 0; i < commitments.Len(); i++ {
		if bits == nil || bits.GetBitAt(i) {
			selected = append(selected, kzg.Commitment(*commitments.Get(i)))
		}
	}
	n := len(selected)
	if n == 0 || n != cells.Len() || n != proofs.Len() {
		return false
	}
	indices := make([]uint64, n)
	data := make([]*kzg.Cell, n)
	ps := make([]kzg.Proof, n)
	for i := range n {
		indices[i] = index
		data[i] = (*kzg.Cell)(cells.Get(i))
		ps[i] = kzg.Proof(*proofs.Get(i))
	}
	return must(kzg.GetPeerDASContext()).VerifyCellKZGProofBatch(selected, indices, data, ps) == nil
}

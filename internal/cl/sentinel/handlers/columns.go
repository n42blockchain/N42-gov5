//go:build n42el

package handlers

import (
	"slices"

	"github.com/libp2p/go-libp2p/core/network"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/sentinel/communication/ssz_snappy"
)

func (c *ConsensusHandlers) columnsByRange(s network.Stream) error {
	req := new(cltypes.ColumnSidecarsByRangeRequest)
	if err := ssz_snappy.DecodeAndReadNoForkDigest(s, req, clparams.FuluVersion); err != nil {
		return err
	}
	if req.Count == 0 || req.Count > c.beaconConfig.MaxRequestBlocksDeneb || req.StartSlot+req.Count < req.StartSlot || !c.validColumns(req.Columns) {
		return ssz_snappy.EncodeAndWrite(s, &emptyString{}, InvalidRequestPrefix)
	}
	if !c.consumeRateLimit(s, int(req.Count)*req.Columns.Length()-1) {
		return nil
	}
	for _, r := range c.chainRoots(req.StartSlot, req.Count) {
		if err := c.writeColumns(s, r, req.Columns); err != nil {
			return err
		}
	}
	return nil
}

func (c *ConsensusHandlers) columnsByRoot(s network.Stream) error {
	req := solid.NewDynamicListSSZ[*cltypes.DataColumnsByRootIdentifier](int(c.beaconConfig.MaxRequestBlocksDeneb))
	if err := ssz_snappy.DecodeAndReadNoForkDigest(s, req, clparams.FuluVersion); err != nil {
		return err
	}
	if req.Len() == 0 || uint64(req.Len()) > c.beaconConfig.MaxRequestBlocksDeneb {
		return ssz_snappy.EncodeAndWrite(s, &emptyString{}, InvalidRequestPrefix)
	}
	cost := 0
	for i := range req.Len() {
		cols := req.Get(i).Columns
		if !c.validColumns(cols) {
			return ssz_snappy.EncodeAndWrite(s, &emptyString{}, InvalidRequestPrefix)
		}
		cost += cols.Length()
	}
	if !c.consumeRateLimit(s, cost-1) {
		return nil
	}
	for i := range req.Len() {
		id := req.Get(i)
		if err := c.writeColumns(s, id.BlockRoot, id.Columns); err != nil {
			return err
		}
	}
	return nil
}

func (c *ConsensusHandlers) validColumns(cols solid.Uint64ListSSZ) bool {
	if cols.Length() == 0 || uint64(cols.Length()) > c.beaconConfig.NumberOfColumns {
		return false
	}
	for i := range cols.Length() {
		if cols.Get(i) >= c.beaconConfig.NumberOfColumns {
			return false
		}
	}
	return true
}

func (c *ConsensusHandlers) writeColumns(s network.Stream, root common.Hash, cols solid.Uint64ListSSZ) error {
	h, ok := c.forkChoiceReader.GetHeader(root)
	if !ok {
		return nil
	}
	indices := make([]uint64, cols.Length())
	for i := range indices {
		indices[i] = cols.Get(i)
	}
	slices.Sort(indices)
	for _, i := range slices.Compact(indices) {
		x, err := c.dataColumnStorage.ReadColumnSidecarByColumnIndex(c.ctx, h.Slot, root, int64(i))
		if err != nil {
			return err
		}
		if x == nil {
			continue
		}
		digest, err := c.ethClock.ComputeForkDigest(h.Slot / c.beaconConfig.SlotsPerEpoch)
		if err != nil {
			return err
		}
		if err := ssz_snappy.EncodeAndWrite(s, x, append([]byte{SuccessfulResponsePrefix}, digest[:]...)...); err != nil {
			return err
		}
	}
	return nil
}

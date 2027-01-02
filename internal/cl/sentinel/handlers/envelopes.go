//go:build n42el

package handlers

import (
	"github.com/libp2p/go-libp2p/core/network"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/sentinel/communication/ssz_snappy"
)

// envelopesByRange leaves out a payload that the chain did not build on.
func (c *ConsensusHandlers) envelopesByRange(s network.Stream) error {
	req := new(cltypes.ExecutionPayloadEnvelopesByRangeRequest)
	if err := ssz_snappy.DecodeAndReadNoForkDigest(s, req, clparams.GloasVersion); err != nil {
		return err
	}
	count := min(req.Count, c.beaconConfig.MaxRequestBlocksDeneb)
	if count == 0 || req.StartSlot+count < count {
		return ssz_snappy.EncodeAndWrite(s, &emptyString{}, InvalidRequestPrefix)
	}
	if !c.consumeRateLimit(s, int(count)-1) {
		return nil
	}
	head := c.hs.Status().HeadRoot
	for _, root := range c.chainRoots(req.StartSlot, count) {
		if h, ok := c.forkChoiceReader.GetHeader(root); !ok {
			continue
		} else if root != head {
			if n := c.forkChoiceReader.Ancestor(head, h.Slot); n.Root != root || n.PayloadStatus != cltypes.PayloadStatusFull {
				continue
			}
		}
		if err := c.writeEnvelope(s, root); err != nil {
			return err
		}
	}
	return nil
}

func (c *ConsensusHandlers) envelopesByRoot(s network.Stream) error {
	req := solid.NewHashList(int(c.beaconConfig.MaxRequestBlocksDeneb))
	if err := ssz_snappy.DecodeAndReadNoForkDigest(s, req, clparams.GloasVersion); err != nil {
		return err
	}
	if req.Length() == 0 || uint64(req.Length()) > c.beaconConfig.MaxRequestBlocksDeneb {
		return ssz_snappy.EncodeAndWrite(s, &emptyString{}, InvalidRequestPrefix)
	}
	if !c.consumeRateLimit(s, req.Length()-1) {
		return nil
	}
	for i := range req.Length() {
		if err := c.writeEnvelope(s, req.Get(i)); err != nil {
			return err
		}
	}
	return nil
}

func (c *ConsensusHandlers) writeEnvelope(s network.Stream, root common.Hash) error {
	h, ok := c.forkChoiceReader.GetHeader(root)
	if !ok || !c.forkChoiceReader.HasEnvelope(root) {
		return nil
	}
	envelope, err := c.forkChoiceReader.ReadEnvelopeFromDisk(root)
	if err != nil {
		return err
	}
	digest, err := c.ethClock.ComputeForkDigest(h.Slot / c.beaconConfig.SlotsPerEpoch)
	if err != nil {
		return err
	}
	return ssz_snappy.EncodeAndWrite(s, envelope, append([]byte{SuccessfulResponsePrefix}, digest[:]...)...)
}

//go:build n42el

package handlers

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/sentinel/communication/ssz_snappy"
)

func TestServeEnvelopes(t *testing.T) {
	c, _ := rangeHandlers(t)
	next := func(s *blockStream) uint64 {
		e := &cltypes.SignedExecutionPayloadEnvelope{Message: cltypes.NewExecutionPayloadEnvelope(c.beaconConfig)}
		require.NoError(t, ssz_snappy.DecodeAndReadNoForkDigest(s, e, clparams.GloasVersion))
		return uint64(e.Message.BeaconBlockRoot[0])
	}
	// The payload of slot 6 is held but not part of the chain.
	require.Equal(t, []uint64{8}, ask(t, &cltypes.ExecutionPayloadEnvelopesByRangeRequest{StartSlot: 5, Count: 4}, c.envelopesByRange, next))
	roots := solid.NewHashList(128)
	roots.Append(common.Hash{5})
	roots.Append(common.Hash{6})
	require.Equal(t, []uint64{6}, ask(t, roots, c.envelopesByRoot, next))
}

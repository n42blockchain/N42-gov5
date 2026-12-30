//go:build n42el

package statechange_test

import (
	"testing"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2/statechange"
	"github.com/stretchr/testify/require"
)

func TestProcessPtcWindow(t *testing.T) {
	cfg := &clparams.MainnetBeaconConfig
	slotsPerEpoch := cfg.SlotsPerEpoch                                // 32
	totalSlots := int((2 + cfg.MinSeedLookahead) * cfg.SlotsPerEpoch) // (2+1)*32 = 96
	lastEpochStart := totalSlots - int(slotsPerEpoch)                 // 64
	ptcSize := int(clparams.PtcSize)                                  // 512

	// Build an initial PTC window with distinguishable values per slot.
	// Epoch 0 slots [0..31]:  validator indices all = slot*10
	// Epoch 1 slots [32..63]: validator indices all = slot*10
	// Epoch 2 slots [64..95]: validator indices all = slot*10
	initial := solid.NewUint64VectorOfVectors(totalSlots, ptcSize)
	for i := 0; i < totalSlots; i++ {
		vec := solid.NewUint64VectorSSZ(ptcSize)
		for j := 0; j < ptcSize; j++ {
			vec.Set(j, uint64(i*10+j))
		}
		initial.Set(i, vec)
	}

	// The current epoch = slot / slotsPerEpoch. Set slot at epoch boundary.
	currentEpoch := uint64(5)
	slot := currentEpoch * slotsPerEpoch                 // slot 160
	nextEpoch := currentEpoch + cfg.MinSeedLookahead + 1 // epoch 7
	nextEpochStartSlot := nextEpoch * slotsPerEpoch      // slot 224

	s := state.New(cfg)
	s.SetVersion(clparams.GloasVersion)
	s.SetSlot(slot)
	s.SetPtcWindow(initial)
	for i := 0; i < 2*int(slotsPerEpoch); i++ {
		v := solid.NewValidator()
		v.SetEffectiveBalance(cfg.MaxEffectiveBalance)
		v.SetExitEpoch(cfg.FarFutureEpoch)
		s.AddValidator(v, cfg.MaxEffectiveBalance)
	}

	require.NoError(t, statechange.ProcessPtcWindow(s))
	captured := s.GetPtcWindow()
	require.Equal(t, totalSlots, captured.Length())

	// Verify shift: positions [0, lastEpochStart) should equal old positions
	// [slotsPerEpoch, totalSlots), i.e., old epochs 1 and 2.
	for i := 0; i < lastEpochStart; i++ {
		oldIdx := i + int(slotsPerEpoch)
		got := captured.Get(i)
		// Check first element to verify correct shift
		require.Equal(t, uint64(oldIdx*10+0), got.Get(0),
			"shifted slot %d should match old slot %d", i, oldIdx)
		// Spot-check last element
		require.Equal(t, uint64(oldIdx*10+ptcSize-1), got.Get(ptcSize-1),
			"shifted slot %d last element should match old slot %d", i, oldIdx)
	}

	// Verify fill: positions [lastEpochStart, totalSlots) hold the PTC of each slot of the next epoch.
	differ := false
	for i := 0; i < int(slotsPerEpoch); i++ {
		want, err := s.ComputePTC(nextEpochStartSlot + uint64(i))
		require.NoError(t, err)
		require.Len(t, want, ptcSize)
		got := captured.Get(lastEpochStart + i)
		for j, v := range want {
			require.Equal(t, v, got.Get(j), "new epoch slot %d member %d", i, j)
		}
		differ = differ || got.Get(0) != captured.Get(lastEpochStart).Get(0)
	}
	require.True(t, differ, "every slot has the same PTC")
}

//go:build n42el

package state_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2"
)

func TestBuilderSweepRejectsOutOfRangeStart(t *testing.T) {
	cfg := clparams.MainnetBeaconConfig
	clparams.ApplyMinimalPreset(&cfg)
	s := state.New(&cfg)
	s.SetVersion(clparams.GloasVersion)
	builders := solid.NewStaticListSSZ[*cltypes.Builder](1, new(cltypes.Builder).EncodingSizeSSZ())
	builders.Append(&cltypes.Builder{})
	s.SetBuilders(builders)
	s.SetNextWithdrawalBuilderIndex(1)
	err := new(eth2.Impl).ProcessWithdrawals(s, nil)
	require.ErrorContains(t, err, "next_withdrawal_builder_index 1 out of range")
	require.Equal(t, uint64(1), s.GetNextWithdrawalBuilderIndex())
}

func TestExitChurnExactEpochBoundary(t *testing.T) {
	cfg := clparams.MainnetBeaconConfig
	clparams.ApplyMinimalPreset(&cfg)
	s := state.New(&cfg)
	s.SetVersion(clparams.FuluVersion)
	first := state.ComputeActivationExitEpoch(&cfg, state.Epoch(s))
	limit := state.GetActivationExitChurnLimit(s)
	require.NotZero(t, limit)
	require.Equal(t, first, s.ComputeExitEpochAndUpdateChurn(limit))
	require.Zero(t, s.ExitBalanceToConsume())
	require.Equal(t, first+1, s.ComputeExitEpochAndUpdateChurn(limit))
	require.Zero(t, s.ExitBalanceToConsume())
	require.Equal(t, first+2, s.ComputeExitEpochAndUpdateChurn(1))
	require.Equal(t, limit-1, s.ExitBalanceToConsume())
}

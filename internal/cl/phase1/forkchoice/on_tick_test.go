//go:build n42el

package forkchoice

import (
	"testing"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/stretchr/testify/require"
)

// A node may be started before the chain's genesis. Its clock stands at slot 0
// until then and follows the real one afterwards.
func TestOnTickBeforeGenesis(t *testing.T) {
	cfg := clparams.MainnetBeaconConfig
	fc := &ForkChoiceStore{beaconCfg: &cfg, genesisTime: 1000}
	fc.time.Store(1000)
	fc.OnTick(940)
	require.Zero(t, fc.Slot())
	fc.OnTick(1000 + 3*cfg.SecondsPerSlot)
	require.EqualValues(t, 3, fc.Slot())
}

//go:build n42el

package handshake

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
)

// A fork passes and no new head sets the status: it has the new digest all the same.
func TestStatusAfterFork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := clparams.MainnetBeaconConfig
		cfg.AltairForkEpoch = 1
		cfg.InitializeForkSchedule()
		clock := eth_clock.NewEthereumClock(uint64(time.Now().Unix()), common.Hash{1}, &cfg)
		h := New(t.Context(), clock, &cfg, nil, nil)
		before, err := clock.CurrentForkDigest()
		require.NoError(t, err)
		h.SetStatus(&cltypes.Status{ForkDigest: before, HeadSlot: 5})
		require.EqualValues(t, before, h.Status().ForkDigest)

		time.Sleep(time.Duration(cfg.SlotsPerEpoch*cfg.SecondsPerSlot) * time.Second)
		after, err := clock.CurrentForkDigest()
		require.NoError(t, err)
		require.NotEqual(t, before, after)
		require.EqualValues(t, after, h.Status().ForkDigest)
		require.EqualValues(t, 5, h.Status().HeadSlot)
	})
}

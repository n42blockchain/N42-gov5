//go:build testhooks

package sync

import (
	"testing"

	"github.com/n42blockchain/N42/internal/testhooks"
)

func TestRangeServingSwitchOnTestChain(t *testing.T) {
	t.Setenv(testhooks.EnvSyncRangeServe, "off")
	if rangeServeService(4242).rangeServingEnabled() {
		t.Fatal("N42_SYNC_RANGE_SERVE=off must disable range serving on a test chain")
	}
}

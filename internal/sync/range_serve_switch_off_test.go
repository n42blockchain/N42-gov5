//go:build !testhooks

package sync

import (
	"testing"

	"github.com/n42blockchain/N42/internal/testhooks"
)

// Without -tags testhooks the injector is not compiled in (AM41).
func TestRangeServingSwitchIgnoredWithoutTestHooks(t *testing.T) {
	t.Setenv(testhooks.EnvSyncRangeServe, "off")
	if !rangeServeService(4242).rangeServingEnabled() {
		t.Fatal("N42_SYNC_RANGE_SERVE=off honoured by a build without testhooks")
	}
}

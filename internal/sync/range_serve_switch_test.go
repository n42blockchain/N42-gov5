package sync

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/internal/testhooks"
	"github.com/n42blockchain/N42/params"
)

func rangeServeService(chainID uint64) *Service {
	svc, _ := newP1CheckService(&params.ChainConfig{N42Profile: params.N42Profile1, ChainID: new(big.Int).SetUint64(chainID)}, nil, &recordingNotifier{})
	return svc
}

func TestRangeServingSwitchProtocols(t *testing.T) {
	for _, p := range []string{syncwire.ProtocolBodiesByRangeV2, syncwire.ProtocolCommitQC} {
		if !rangeServingProtocol(p) {
			t.Fatalf("%s must be switched off", p)
		}
	}
	for _, p := range []string{syncwire.ProtocolQMDBStatus, syncwire.ProtocolQMDBManifest, syncwire.ProtocolQMDBTwigs, syncwire.ProtocolCodeByHash} {
		if rangeServingProtocol(p) {
			t.Fatalf("%s must stay served", p)
		}
	}
}

// Range serving is on by default, and N42_SYNC_RANGE_SERVE=off never stops
// it on the production chain id, in any build (AM41).
func TestRangeServingOnByDefaultAndOnProduction(t *testing.T) {
	t.Setenv(testhooks.EnvSyncRangeServe, "")
	if !rangeServeService(4242).rangeServingEnabled() {
		t.Fatal("range serving must be on by default")
	}
	t.Setenv(testhooks.EnvSyncRangeServe, "off")
	if !rangeServeService(testhooks.ProductionChainID).rangeServingEnabled() {
		t.Fatal("N42_SYNC_RANGE_SERVE=off honoured on chain 1144")
	}
	if !(&Service{cfg: &config{}}).rangeServingEnabled() {
		t.Fatal("N42_SYNC_RANGE_SERVE=off honoured on an unknown chain id")
	}
}

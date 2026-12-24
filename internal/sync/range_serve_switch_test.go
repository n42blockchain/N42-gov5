package sync

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/internal/sync/v11"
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
			t.Fatalf("%s must not depend on the switch of the range servers", p)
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

// The state is served only where it was switched on, and only on a profile-1
// chain on QMDB.
func TestStateServingIsOffByDefault(t *testing.T) {
	state := map[string]bool{syncwire.ProtocolQMDBStatus: true, syncwire.ProtocolQMDBManifest: true,
		syncwire.ProtocolQMDBTwigs: true, syncwire.ProtocolCodeByHash: true}
	count := func(s *Service) (served, others int) {
		for _, e := range s.v11Handlers() {
			if state[e.proto] {
				served++
			} else {
				others++
			}
		}
		return served, others
	}
	if served, others := count(rangeServeService(4242)); served != 0 || others != 2 {
		t.Fatalf("off: %d state protocols, %d others", served, others)
	}
	on := &Service{cfg: &config{serveState: true}}
	on.stateSyncOnce.Do(func() { on.stateSync = &v11.Server{} }) // as on a chain that can serve
	if served, others := count(on); served != len(state) || others != 2 {
		t.Fatalf("on: %d state protocols, %d others", served, others)
	}
	noQMDB := &Service{cfg: &config{serveState: true}}
	if served, _ := count(noQMDB); served != 0 {
		t.Fatalf("no chain to serve from: %d state protocols", served)
	}
}

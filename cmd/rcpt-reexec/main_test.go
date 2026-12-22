package main

import (
	"math/big"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/params"
)

// TestRuleSummaryWhitelist checks that the printed rules carry only the
// whitelisted fields and never config content such as the committee-pool seed.
func TestRuleSummaryWhitelist(t *testing.T) {
	seed := "0x" + strings.Repeat("ab", 32)
	cfg := &params.ChainConfig{
		ChainID:         big.NewInt(4242),
		LondonBlock:     big.NewInt(7),
		GlamsterdamTime: big.NewInt(0),
		Consensus:       params.HotStuffConsensus,
		HotStuff: &params.HotStuffConfig{
			Period:        8,
			CommitteePool: &params.HotStuffCommitteePoolConfig{Enabled: true, SeedHex: seed, PoolSize: 200000},
		},
	}
	got := ruleSummary(cfg)
	for _, bad := range []string{seed, strings.Repeat("ab", 32), "seedHex", "committeePool", "200000", "{", "&"} {
		if strings.Contains(got, bad) {
			t.Fatalf("summary leaks %q: %s", bad, got)
		}
	}
	allowed := map[string]bool{"chainId": true, "homestead": true, "berlin": true, "london": true, "merge": true,
		"shanghaiT": true, "cancunT": true, "pragueT": true, "osakaT": true, "amsterdamT": true, "glamsterdamT": true, "consensus": true}
	fields := strings.Fields(got)
	if len(fields) != len(allowed) {
		t.Fatalf("want %d fields, got %d: %s", len(allowed), len(fields), got)
	}
	for _, f := range fields {
		k, _, ok := strings.Cut(f, "=")
		if !ok || !allowed[k] {
			t.Fatalf("field %q is not whitelisted: %s", f, got)
		}
	}
	for _, want := range []string{"chainId=4242", "london=7", "glamsterdamT=0", "consensus=hotstuff", "berlin=<nil>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary misses %q: %s", want, got)
		}
	}
}

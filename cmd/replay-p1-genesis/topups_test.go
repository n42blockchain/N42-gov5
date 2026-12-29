package main

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal"
)

func TestDropTopups(t *testing.T) {
	original := internal.GenesisByChainName("mainnet").Alloc
	alloc := conf.GenesisAlloc{}
	withCode := 0
	for a, acc := range internal.GenesisByChainName("mainnet_qmdb_staggered").Alloc {
		alloc[a] = acc
		if len(acc.Code) > 0 {
			withCode++
		}
	}
	if n := dropTopups(alloc, original); n != 624 {
		t.Errorf("%d addresses set back, want the 624 that were topped up", n)
	}
	if len(alloc) != len(original)+withCode+1 {
		t.Errorf("%d accounts, want the %d of the source, %d contracts and the grant", len(alloc), len(original), withCode)
	}
	for a, o := range original {
		if alloc[a].Balance != o.Balance {
			t.Errorf("%s: %s, want %s", a.Hex(), alloc[a].Balance, o.Balance)
		}
	}
	topped := types.HexToAddress("0x17d2C7d9c9eEC01400B205e119Dd9398A11C0E70")
	if _, ok := alloc[topped]; ok || alloc[hardForkGrant].Balance == "" {
		t.Error("a topped-up address stayed, or the grant went")
	}
}

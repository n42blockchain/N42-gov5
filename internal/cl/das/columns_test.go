//go:build n42el

package das

import (
	"slices"
	"testing"

	"github.com/n42blockchain/N42/internal/cl/clparams"
)

func TestColumnPlan(t *testing.T) {
	cfg := clparams.BeaconChainConfig{NumberOfColumns: 128, NumberOfCustodyGroups: 128, CustodyRequirement: 4, SamplesPerSlot: 8}
	p, err := NewColumnPlan([32]byte{}, &cfg)
	if err != nil || !slices.Equal(p.Custody, []uint64{1, 17, 87, 102}) || !slices.Equal(p.Samples, []uint64{1, 17, 19, 42, 75, 87, 102, 117}) {
		t.Fatalf("%+v: %v", p, err)
	}
	cfg.NumberOfCustodyGroups = 8
	cfg.SamplesPerSlot = 4
	p, err = NewColumnPlan([32]byte{}, &cfg)
	if err != nil || len(p.Samples) != 128 || len(p.Custody) != 64 || !slices.IsSorted(p.Custody) {
		t.Fatalf("%+v: %v", p, err)
	}
	for _, n := range []uint64{0, 4, 9, 129} {
		cfg.NumberOfCustodyGroups = n
		if _, err := NewColumnPlan([32]byte{}, &cfg); err == nil {
			t.Fatalf("accepted %d groups", n)
		}
	}
}

func TestCustodyStatus(t *testing.T) {
	cfg := &clparams.MainnetBeaconConfig
	plan, err := NewColumnPlan([32]byte{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	low := uint64(0)
	s := CustodyStatus{Plan: plan, Count: cfg.CustodyRequirement, Anchor: 9, Lowest: func() uint64 { return low }}
	held, err := s.GetMyCustodyColumns()
	if err != nil || len(held) != 4 || s.GetRealCgc() != 4 || s.GetAdvertisedCgc() != 4 || s.IsSupernode() || s.GetEarliestAvailableSlot() != 10 {
		t.Fatalf("wrong custody status: %v %v", held, err)
	}
	low = 18
	if s.GetEarliestAvailableSlot() != 18 {
		t.Fatal("advertised pruned history")
	}
}

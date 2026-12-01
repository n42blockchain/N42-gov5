package hotstuff

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/params"
)

// TestEnterRuleForChainMatchesEngine keeps EnterRuleForChain (used by the
// snapshot import to print CP1MinFloor) equal to the rule the adapter gives
// its engine, for a Profile-1 chain and for a legacy chain.
func TestEnterRuleForChainMatchesEngine(t *testing.T) {
	rotateFrom := uint64(77)
	cases := []struct {
		name string
		cc   *params.ChainConfig
	}{
		{"profile1-t8-e200", &params.ChainConfig{ChainID: big.NewInt(1), N42Profile: params.N42Profile1,
			HotStuff: &params.HotStuffConfig{LeaderTenure: 8, EpochLength: 200}}},
		{"legacy-rotate", &params.ChainConfig{ChainID: big.NewInt(1),
			HotStuff: &params.HotStuffConfig{LeaderTenure: 4, EpochLength: 100, RotateOnTimeoutView: &rotateFrom}}},
		{"legacy-plain", &params.ChainConfig{ChainID: big.NewInt(1), HotStuff: &params.HotStuffConfig{}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			h := New(c.cc.HotStuff, c.cc)
			h.Authorize(setup.validators[0].Address, setup.keys[0])
			if err := h.InitEngine(setup.validators, setup.f); err != nil {
				t.Fatal(err)
			}
			got, want := EnterRuleForChain(c.cc), h.Engine().EnterRule()
			if got != want {
				t.Fatalf("EnterRuleForChain %+v, engine %+v", got, want)
			}
		})
	}
	p1 := cases[0].cc
	if got := CP1MinFloor(100, EnterRuleForChain(p1)); got != 104 {
		t.Fatalf("CP1MinFloor(100) at tenure 8 = %d, want 104", got)
	}
}

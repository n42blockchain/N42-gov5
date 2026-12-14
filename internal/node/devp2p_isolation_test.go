package node

import (
	"testing"

	"github.com/n42blockchain/N42/conf"
)

func TestIsolatedDevP2P(t *testing.T) {
	if isolatedDevP2P(nil) || isolatedDevP2P(&conf.Config{}) {
		t.Fatal("missing configuration must preserve the default")
	}
	for _, tt := range []struct {
		ip          string
		noDiscovery bool
		peers       int
		want        bool
	}{
		{"127.0.0.1", true, 0, true},
		{"::1", true, 0, true},
		{"127.0.0.1", false, 0, false},
		{"127.0.0.1", true, 1, false},
		{"0.0.0.0", true, 0, false},
		{"", true, 0, false},
	} {
		cfg := &conf.Config{P2PCfg: &conf.P2PConfig{LocalIP: tt.ip, NoDiscovery: tt.noDiscovery, MaxPeers: tt.peers}}
		if got := isolatedDevP2P(cfg); got != tt.want {
			t.Errorf("case %+v: got %t", tt, got)
		}
	}
}

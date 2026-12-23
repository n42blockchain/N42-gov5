package node

import (
	"slices"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestConfiguredPeers(t *testing.T) {
	member, allowed, static := vaRandomID(t), vaRandomID(t), vaRandomID(t)
	got := configuredPeers([]peer.ID{member}, []peer.ID{allowed}, []string{
		"/ip4/10.0.0.2/tcp/61016/p2p/" + static.String(),
		"/ip4/10.0.0.3/tcp/61016/p2p/" + member.String(), // named twice
		"/ip4/10.0.0.4/tcp/61016",                        // no peer id
	})
	want := []peer.ID{member, allowed, static}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := configuredPeers(nil, nil, nil); len(got) != 0 {
		t.Fatalf("got %v from nothing", got)
	}
}

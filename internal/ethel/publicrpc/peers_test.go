package publicrpc

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/params"
)

type fakePeers []string

func (p *fakePeers) AddPeer(url string) error { *p = append(*p, url); return nil }
func (p *fakePeers) PeerCount() int           { return len(*p) }

// admin_addPeer is served only when asked for; net_peerCount always reports
// the devp2p peers.
func TestAdminAddPeerIsOptIn(t *testing.T) {
	for _, admin := range []bool{false, true} {
		peers := &fakePeers{}
		s, err := New(Config{Enabled: true, Host: "127.0.0.1", Peers: peers, Admin: admin}, &params.ChainConfig{ChainID: big.NewInt(1)}, nil, nil, nil)
		require.NoError(t, err)
		require.NoError(t, s.Start(context.Background()))
		defer s.Stop()
		client, err := jsonrpc.Dial("http://" + s.Addr().String())
		require.NoError(t, err)
		defer client.Close()

		var added bool
		err = client.CallContext(context.Background(), &added, "admin_addPeer", "enode://x")
		require.Equal(t, admin, err == nil, "%v", err)
		require.Equal(t, admin, added)
		var count string
		require.NoError(t, client.CallContext(context.Background(), &count, "net_peerCount"))
		require.Equal(t, map[bool]string{false: "0x0", true: "0x1"}[admin], count)
	}
}

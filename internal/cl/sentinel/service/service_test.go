//go:build n42el

package service

import (
	"io"
	"testing"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/protocol"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/depshim/sentinelproto"
	"github.com/n42blockchain/N42/internal/cl/p2p"
	"github.com/n42blockchain/N42/internal/cl/sentinel"
	"github.com/n42blockchain/N42/internal/cl/sentinel/communication"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
	log "github.com/n42blockchain/N42/lib/log/v3"
)

type testManager struct {
	p2p.P2PManager
	host host.Host
}

func (m testManager) Host() host.Host { return m.host }

type testClock struct{ eth_clock.EthereumClock }

func (testClock) CurrentForkDigest() (common.Bytes4, error) { return common.Bytes4{}, nil }

func TestServerErrorKeepsPeerForEnvelopeByRoot(t *testing.T) {
	net, err := mocknet.FullMeshConnected(2)
	require.NoError(t, err)
	defer net.Close()
	hosts := net.Hosts()
	local, remote := hosts[0], hosts[1]
	cfg := &sentinel.SentinelConfig{}
	cfg.NetworkConfig = &clparams.NetworkConfig{}
	cfg.MaxPeerCount = 1
	ctx := t.Context()
	logger := log.New()
	node, err := sentinel.New(ctx, cfg, testClock{}, nil, nil, nil, logger, nil, nil, nil, testManager{host: local})
	require.NoError(t, err)
	server := NewSentinelServer(ctx, node, logger)
	byRange := communication.ExecutionPayloadEnvelopesByRangeProtocolV1
	byRoot := communication.ExecutionPayloadEnvelopesByRootProtocolV1
	for topic, code := range map[string]byte{byRange: 2, byRoot: 0} {
		remote.SetStreamHandler(protocol.ID(topic), func(s network.Stream) {
			defer s.Close()
			io.Copy(io.Discard, s)
			s.Write([]byte{code})
		})
	}
	_, err = server.SendRequest(ctx, &sentinelproto.RequestData{Topic: byRange})
	require.ErrorContains(t, err, "peer error code: 2")
	reply, err := server.SendRequest(ctx, &sentinelproto.RequestData{Topic: byRoot})
	require.NoError(t, err)
	require.Equal(t, remote.ID().String(), reply.Peer.Pid)
}

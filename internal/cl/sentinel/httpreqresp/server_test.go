//go:build n42el

package httpreqresp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/n42blockchain/N42/internal/cl/sentinel/communication"
)

func TestEmptyRangeResponse(t *testing.T) {
	sender, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	remote, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	if err := sender.Connect(t.Context(), peer.AddrInfo{ID: remote.ID(), Addrs: remote.Addrs()}); err != nil {
		t.Fatal(err)
	}
	for _, topic := range []string{communication.DataColumnSidecarsByRootProtocolV1, communication.DataColumnSidecarsByRangeProtocolV1, communication.BeaconBlocksByRangeProtocolV2, communication.ExecutionPayloadEnvelopesByRangeProtocolV1, communication.StatusProtocolV2} {
		remote.SetStreamHandler(protocol.ID(topic), func(s network.Stream) { defer s.Close(); io.Copy(io.Discard, s) })
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(PeerIdHeader, remote.ID().String())
		req.Header.Set(TopicHeader, topic)
		w := httptest.NewRecorder()
		NewRequestHandler(sender).ServeHTTP(w, req)
		if topic == communication.StatusProtocolV2 {
			if w.Code == http.StatusOK {
				t.Fatal("accepted empty status")
			}
			continue
		}
		if w.Code != http.StatusOK || w.Header().Get(ResponseCodeHeader) != "0" || w.Body.Len() != 0 {
			t.Errorf("%s: HTTP %d, %s", topic, w.Code, w.Body)
		}
	}
}

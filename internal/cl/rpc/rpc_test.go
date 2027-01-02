//go:build n42el

package rpc

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/depshim/sentinelproto"
)

type countingSentinel struct {
	sentinelproto.SentinelClient
	at []time.Time
}

func (c *countingSentinel) SendRequest(context.Context, *sentinelproto.RequestData, ...grpc.CallOption) (*sentinelproto.ResponseData, error) {
	c.at = append(c.at, time.Now())
	return &sentinelproto.ResponseData{Peer: &sentinelproto.Peer{}}, nil
}

// However hard the callers press, no 60 seconds hold 100 requests or 500 blocks.
func TestRequestPace(t *testing.T) {
	for _, slots := range []uint64{1, 64} {
		synctest.Test(t, func(t *testing.T) {
			peer := new(countingSentinel)
			b := NewBeaconRpcP2P(t.Context(), peer, &clparams.MainnetBeaconConfig, nil, nil)
			for range 300 {
				if _, _, err := b.SendBeaconBlocksByRangeReq(t.Context(), 1, slots); err != nil {
					t.Fatal(err)
				}
			}
			most := 0
			for i, j := 0, 0; i < len(peer.at); i++ {
				for peer.at[i].Sub(peer.at[j]) > time.Minute {
					j++
				}
				most = max(most, i-j+1)
			}
			if most >= 100 || uint64(most)*slots >= 500 {
				t.Fatalf("%d requests for %d slots each in a minute", most, slots)
			}
			t.Logf("%d requests for %d slots each in a minute", most, slots)
		})
	}
}

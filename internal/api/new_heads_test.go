package api

import (
	"encoding/json"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/api/filters"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/params"
)

// A newHeads subscriber gets the hash that the next head names as its parent, and the fields
// of the header calls.
func TestNewHeadsLinkByHash(t *testing.T) {
	cfg := &params.ChainConfig{Consensus: params.HotStuffConsensus, ShanghaiTime: big.NewInt(0)}
	api := NewAPI(newPreciseChainStub(cfg, nil, makeTestBlock(types.Hash{}, 0, 1)), nil, nil, &fakeTxsPool{}, nil, cfg)
	fa := filters.NewFilterAPI(api, time.Minute)
	t.Cleanup(fa.Close)
	srv := jsonrpc.NewServer()
	t.Cleanup(srv.Stop)
	require.NoError(t, srv.RegisterName("eth", fa))
	web := httptest.NewServer(srv.WebsocketHandler([]string{"*"}))
	t.Cleanup(web.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(web.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_subscribe","params":["newHeads"]}`)))
	var answer struct{ Result string }
	require.NoError(t, conn.ReadJSON(&answer))
	require.NotEmpty(t, answer.Result)
	got := make(chan map[string]interface{}, 256)
	go func() {
		for {
			var m struct {
				Params struct{ Result map[string]interface{} }
			}
			if conn.ReadJSON(&m) != nil {
				return
			}
			got <- m.Params.Result
		}
	}()

	const first = 7_000_001
	parent := types.Hash{1}
	for n := uint64(first); n < first+3; n++ {
		slot := n * 3
		h := &block.Header{ParentHash: parent, Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(7), SlotNumber: &slot}
		// The subscription begins a moment after the answer: a head may have to be sent again.
		var head map[string]interface{}
		for i := 0; head == nil && i < 100; i++ {
			event.GlobalEvent.Send(common.ChainHighestBlock{Block: *block.NewBlock(h, nil).(*block.Block), Inserted: true})
			select {
			case head = <-got:
				if head["number"] != hexutil.EncodeUint64(n) {
					head = nil
				}
			case <-time.After(50 * time.Millisecond):
			}
		}
		require.NotNil(t, head, "no head %d", n)
		require.Equal(t, h.Hash().Hex(), head["hash"])
		require.Equal(t, parent.Hex(), head["parentHash"])
		want, err := json.Marshal(RPCMarshalHeader(h, cfg))
		require.NoError(t, err)
		var fields map[string]interface{}
		require.NoError(t, json.Unmarshal(want, &fields))
		delete(fields, "withdrawals")
		require.Equal(t, fields, head)
		parent = h.Hash()
	}
}

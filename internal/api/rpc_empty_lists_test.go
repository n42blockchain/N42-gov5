package api

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	avmtypes "github.com/n42blockchain/N42/common/avmtypes"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

// jsonFields returns the raw JSON of every member of the object that v
// marshals to, which is what a client reads.
func jsonFields(t *testing.T, v interface{}) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	return fields
}

// An empty list is [] on the wire, never null, as Ethereum tools expect. All
// clients of the chain follow the same rule.
func TestRPCEmptyListsAreNotNull(t *testing.T) {
	fx := apiXGetChainFixture(t)
	api := apiXNewAPIForFixture(fx)
	bcAPI := NewBlockChainAPI(api)
	txAPI := NewTransactionAPI(api, new(AddrLocker))
	ctx := context.Background()

	// Receipt of a plain transfer: no logs.
	transfer := fx.ValueTransferTxs[0]
	receipt, err := txAPI.GetTransactionReceipt(ctx, avmtypes.FromastHash(transfer.Hash()))
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Equal(t, "[]", string(jsonFields(t, receipt)["logs"]))

	// Receipt of the contract call: one LOG0, so no topics.
	receipt, err = txAPI.GetTransactionReceipt(ctx, avmtypes.FromastHash(fx.CallTx.Hash()))
	require.NoError(t, err)
	require.NotNil(t, receipt)
	var logs []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(jsonFields(t, receipt)["logs"], &logs))
	require.Len(t, logs, 1)
	require.Equal(t, "[]", string(logs[0]["topics"]))

	// The same two shapes in eth_getBlockReceipts, over the whole chain.
	var withoutLogs, withoutTopics int
	for _, blk := range fx.Blocks {
		receipts, err := bcAPI.GetBlockReceipts(ctx, jsonrpc.BlockNumberOrHashWithHash(blk.Hash(), false))
		require.NoError(t, err)
		require.Len(t, receipts, len(blk.Transactions()))
		for _, r := range receipts {
			field := jsonFields(t, r)["logs"]
			if len(r.Logs) == 0 {
				require.Equal(t, "[]", string(field))
				withoutLogs++
				continue
			}
			var logs []map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(field, &logs))
			for i, l := range r.Logs {
				if len(l.Topics) == 0 {
					require.Equal(t, "[]", string(logs[i]["topics"]))
					withoutTopics++
				}
			}
		}
	}
	require.NotZero(t, withoutLogs)
	require.NotZero(t, withoutTopics)

	// A block without transactions: the genesis block.
	require.Empty(t, fx.Genesis.Transactions())
	for _, fullTx := range []bool{false, true} {
		blk, err := bcAPI.GetBlockByNumber(ctx, jsonrpc.BlockNumber(0), fullTx)
		require.NoError(t, err)
		require.NotNil(t, blk)
		fields := jsonFields(t, blk)
		require.Equal(t, "[]", string(fields["transactions"]))
		require.Equal(t, "[]", string(fields["uncles"]))
	}
}

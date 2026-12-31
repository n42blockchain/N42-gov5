package api

import (
	"context"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

// A stop right after a block was stored, before forkchoiceUpdated came to its
// end, must leave a head whose state the database holds: the node then goes on
// with that block or with its sibling.
func TestStopAfterStoringABlock(t *testing.T) {
	for _, name := range []string{"same block", "sibling"} {
		t.Run(name, func(t *testing.T) {
			c := newContractChain(t, 1)
			require.Empty(t, c.run(t, "cs ", false))
			head := c.adapter.CurrentHeadHash()

			key := c.keys[3]
			from := crypto.PubkeyToAddress(key.PublicKey)
			build := func() *ExecutionPayloadV1 {
				c.time += 12
				tx, err := transaction.SignTx(transaction.NewTransaction(0, from, &types.Address{0xee}, uint256.NewInt(c.time), 21000,
					uint256.NewInt(2_000_000_000), nil), transaction.NewLondonSigner(c.cfg.ChainID), key)
				require.NoError(t, err)
				c.pool.pending = map[types.Address][]*transaction.Transaction{from: {tx}}
				payload := c.fetch(t, c.start(t, head, c.time, 1))
				require.Len(t, payload.Transactions, 1)
				return payload
			}
			stored := build()
			next := stored
			if name == "sibling" {
				next = build()
			}
			blk, err := executionPayloadV1ToBlock(stored)
			require.NoError(t, err)
			result, err := c.adapter.executePayloadDetailed(blk.(*block.Block), nil, nil, nil, false)
			require.NoError(t, err)
			require.NoError(t, result.validationError)

			// The next start knows only the database.
			c.adapter = NewEngineStateAdapter(c.api.db, nil, c.cfg, &apiTestEngine{})
			c.engine = NewEngineAPIV1(NewBlockChainAPI(c.api))
			c.engine.SetStateAdapter(c.adapter)
			clear(c.api.engineOverlay.stateByHash)

			status, err := c.engine.NewPayloadV1(context.Background(), next)
			require.NoError(t, err)
			require.Equal(t, PayloadStatusValid, status.Status, statusString(status))
			resp, err := c.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: next.BlockHash}, nil)
			require.NoError(t, err)
			require.Equal(t, PayloadStatusValid, resp.PayloadStatus.Status)
			require.Equal(t, next.BlockHash, c.adapter.CurrentHeadHash())
		})
	}
}

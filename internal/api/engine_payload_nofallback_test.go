// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
	"github.com/n42blockchain/N42/tests/eest"
)

// noWriteDB refuses write transactions, so no payload can be built on it.
type noWriteDB struct{ kv.RwDB }

func (noWriteDB) BeginRw(context.Context) (kv.RwTx, error) { return nil, context.Canceled }

// TestPayloadHasTheStateOfItsBlock: a payload built without a transaction pool
// passes newPayload, although system calls change the state of each block, and
// a payload that can't be built has no id. The head is valid in both cases.
func TestPayloadHasTheStateOfItsBlock(t *testing.T) {
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevTables })
	ctx, root := context.Background(), types.Hash{0xbe}

	for _, fork := range []string{"Paris", "Shanghai", "Cancun", "Prague", "Osaka", "Amsterdam"} {
		t.Run(fork, func(t *testing.T) {
			cfg, err := eest.ChainConfig(fork, nil)
			require.NoError(t, err)
			alloc := conf.GenesisAlloc{}
			for _, d := range internalcore.PragueSystemContractDeployments() {
				alloc[d.Address] = d.Account
			}
			alloc[params.BeaconRootsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: params.BeaconRootsCode}
			for _, queue := range []types.Address{vm.BuilderDepositRequestsAddress, vm.BuilderExitRequestsAddress} {
				alloc[queue] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
			}
			n := newBranchNode(t, cfg, alloc, true)
			n.api.txspool = nil
			blob, v4 := NewEngineAPIBlob(n.engine.api), NewEngineAPIv4(n.engine.api)
			blob.SetStateAdapter(n.adapter)
			v4.SetStateAdapter(n.adapter)

			state := &ForkchoiceStateV1{HeadBlockHash: n.genesis}
			start := func() *PayloadID {
				var resp *ForkchoiceUpdatedResponseV3
				v1 := PayloadAttributesV1{Timestamp: 12, SuggestedFeeRecipient: types.Address{0xfe}}
				switch fork {
				case "Paris":
					resp, err = n.engine.ForkchoiceUpdatedV1(ctx, state, &v1)
				case "Shanghai":
					resp, err = n.engine.ForkchoiceUpdatedV2(ctx, state, &PayloadAttributesV2{PayloadAttributesV1: v1, Withdrawals: []*Withdrawal{}})
				case "Amsterdam":
					slot, gas := hexutil.Uint64(1), hexutil.Uint64(30_000_000)
					resp, err = v4.ForkchoiceUpdatedV4(ctx, state, &PayloadAttributesV4{
						Timestamp: 12, SuggestedFeeRecipient: v1.SuggestedFeeRecipient, Withdrawals: []*Withdrawal{}, ParentBeaconBlockRoot: &root,
						SlotNumber: &slot, TargetGasLimit: &gas,
					}, nil)
				default:
					resp, err = blob.ForkchoiceUpdatedV3(ctx, state, &PayloadAttributesV3{
						Timestamp: 12, SuggestedFeeRecipient: v1.SuggestedFeeRecipient, Withdrawals: []*Withdrawal{}, ParentBeaconBlockRoot: &root,
					})
				}
				require.NoError(t, err)
				require.Equal(t, PayloadStatusValid, resp.PayloadStatus.Status)
				require.Equal(t, n.genesis, *resp.PayloadStatus.LatestValidHash)
				return resp.PayloadID
			}

			good := n.api.db
			n.api.db = noWriteDB{good}
			require.Nil(t, start())
			n.api.db = good
			id := start()
			require.NotNil(t, id)
			built := n.api.engineOverlay.builtPayload(*id)
			var status *PayloadStatusV1
			switch fork {
			case "Paris":
				status, err = n.engine.NewPayloadV1(ctx, built.v1)
			case "Shanghai":
				status, err = n.engine.NewPayloadV2(ctx, built.v2)
			case "Cancun":
				status, err = blob.NewPayloadV3(ctx, built.v3, []types.Hash{}, &root)
			case "Amsterdam":
				answer, gerr := v4.GetPayloadV6(ctx, *id)
				require.NoError(t, gerr)
				status, err = v4.NewPayloadV5(ctx, answer.ExecutionPayload, []types.Hash{}, &root, answer.ExecutionRequests)
			default:
				status, err = v4.NewPayloadV4(ctx, built.v4, []types.Hash{}, &root, built.executionRequests)
			}
			require.NoError(t, err)
			require.Equal(t, PayloadStatusValid, status.Status, "%v", status.ValidationError)
		})
	}
}

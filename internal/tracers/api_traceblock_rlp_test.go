// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package tracers_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/holiman/uint256"

	types "github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	common "github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/tracers"
	"github.com/n42blockchain/N42/lib/kv"
	modstate "github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// fundedBackend answers with a state in which rich accounts can pay.
type fundedBackend struct {
	*configuredBackend
	rich []common.Address
}

func (b *fundedBackend) StateAtBlock(ctx context.Context, tx kv.Tx, block *types.Block) (*modstate.IntraBlockState, error) {
	ibs, err := b.configuredBackend.StateAtBlock(ctx, tx, block)
	for _, a := range b.rich {
		ibs.AddBalance(a, uint256.MustFromDecimal("1000000000000000000000"))
	}
	return ibs, err
}

// TestTraceBlockFromRLP: debug_traceBlock takes a block in the form the node
// itself writes, with the short header of the first forks and with the header
// of a Profile-1 chain, and traces every transaction of it.
func TestTraceBlockFromRLP(t *testing.T) {
	read := func(path string, v any) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, v)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var chain struct {
		Genesis struct{ Config *params.ChainConfig }
		Blocks  []struct {
			Hash common.Hash
			RLP  hexutil.Bytes
		}
	}
	read("../testdata/profile1/chains/fork_chain_t.json", &chain)
	var next struct {
		FileHex hexutil.Bytes `json:"file_hex"`
	}
	read("../snapshotjoin/testdata/cp1_next_block_vector.json", &next)

	var source types.Block
	if err := source.Unmarshal(next.FileHex); err != nil {
		t.Fatal(err)
	}
	short := types.NewBlock(&types.Header{
		ParentHash: common.HexToHash("0x01"), Number: uint256.NewInt(7), Difficulty: uint256.NewInt(2), GasLimit: 30_000_000, Time: 1,
	}, source.Transactions()[:1]).(*types.Block)
	shortRLP, err := short.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	legacy := *params.TestChainConfig
	legacy.ChainID = source.Transactions()[0].ChainId().ToBig()

	for name, tc := range map[string]struct {
		cfg  *params.ChainConfig
		rlp  []byte
		hash common.Hash
		txs  int
	}{
		"short header":     {&legacy, shortRLP, short.Hash(), 1},
		"profile-1 header": {chain.Genesis.Config, chain.Blocks[1].RLP, chain.Blocks[1].Hash, 11},
	} {
		t.Run(name, func(t *testing.T) {
			var block types.Block
			if err := block.Unmarshal(tc.rlp); err != nil {
				t.Fatal(err)
			}
			if block.Hash() != tc.hash || len(block.Transactions()) != tc.txs {
				t.Fatalf("test block %v with %d transactions", block.Hash(), len(block.Transactions()))
			}
			backend := &fundedBackend{configuredBackend: &configuredBackend{newLiveFakeBackend(t), tc.cfg}}
			signer := transaction.MakeSignerWithTimestamp(tc.cfg, block.Number64().ToBig(), block.Time())
			for _, tx := range block.Transactions() {
				msg, err := tx.AsMessage(signer, block.BaseFee64())
				if err != nil {
					t.Fatal(err)
				}
				backend.rich = append(backend.rich, msg.From())
			}
			res, err := tracers.NewAPI(backend).TraceBlock(context.Background(), tc.rlp, nil)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			var got []struct{ TxHash common.Hash }
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.txs {
				t.Fatalf("%d traces, want %d", len(got), tc.txs)
			}
			for i, tx := range block.Transactions() {
				if got[i].TxHash != tx.Hash() {
					t.Fatalf("trace %d is of %v, want %v", i, got[i].TxHash, tx.Hash())
				}
			}
		})
	}
}

package internal_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/avmtypes"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	core "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/api/filters"
	"github.com/n42blockchain/N42/internal/consensus"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

// p1FilterBackend serves the filter API from a profile-1 test node.
type p1FilterBackend struct{ c *core.P1LogChainForTest }

func (b p1FilterBackend) TxsPool() common.ITxsPool       { return nil }
func (b p1FilterBackend) Database() kv.RwDB              { return b.c.DB }
func (b p1FilterBackend) Engine() consensus.Engine       { return nil }
func (b p1FilterBackend) BlockChain() common.IBlockChain { return b.c.Chain }
func (b p1FilterBackend) GetEvm(context.Context, core.Message, evmtypes.IntraBlockState, block.IHeader, *vm2.Config) (*vm2.EVM, func() error, error) {
	return nil, func() error { return nil }, nil
}

// logInitcode is creation code whose constructor emits LOG1(topic) with no
// data and returns no runtime: the log's address is the created contract.
func logInitcode(topic types.Hash) []byte {
	code := append([]byte{0x7f}, topic[:]...)               // PUSH32 topic
	return append(code, 0x60, 0x00, 0x60, 0x00, 0xa1, 0x00) // PUSH1 0 (size), PUSH1 0 (offset), LOG1, STOP
}

// criteria decodes a JSON eth_getLogs / eth_newFilter argument, the way the
// RPC server does.
func criteria(t *testing.T, s string) filters.FilterCriteria {
	t.Helper()
	var c filters.FilterCriteria
	if err := json.Unmarshal([]byte(s), &c); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return c
}

// TestGetLogsProfile1DeferredBloom: on profile 1 the header of block N
// carries block N-1's logsBloom (deferred execution, depth 1). Every log
// query shape must return block K's one log exactly once, with K below the
// tip (header K+1 carries K's bloom) and at the tip (no header K+1):
// address, topic0 and address+topic0 filters over [K,K] and [K-1,K+1] and by
// block hash, through eth_getLogs and eth_newFilter + eth_getFilterLogs.
func TestGetLogsProfile1DeferredBloom(t *testing.T) {
	c := core.NewP1LogChainForTest(t)
	topic := types.HexToHash("0x5eed000000000000000000000000000000000000000000000000000000000042")
	contract := crypto.CreateAddress(c.Sender, 0)
	api := filters.NewFilterAPI(p1FilterBackend{c}, time.Minute)

	c.Add() // block K-1: no logs
	c.CommitTip()
	k := uint64(len(c.Blocks) + 1)

	shapes := map[string]string{
		"address":       fmt.Sprintf(`"address":"%v"`, contract),
		"topic0":        fmt.Sprintf(`"topics":["%v"]`, topic),
		"address+topic": fmt.Sprintf(`"address":["%v"],"topics":[["%v"]]`, contract, topic),
	}

	logBlk, logRes := c.Add(c.Sign(nil, 0, logInitcode(topic)))
	c.CommitTip()
	if logBlk.Number64().Uint64() != k {
		t.Fatalf("log block is %d, want %d", logBlk.Number64().Uint64(), k)
	}
	if !logRes.Bloom.Test(contract.Bytes()) || !logRes.Bloom.Test(topic[:]) {
		t.Fatalf("block %d's executed bloom lacks the log", k)
	}
	if h := logBlk.Header().(*block.Header); h.Bloom.Test(contract.Bytes()) || h.Bloom.Test(topic[:]) {
		t.Fatalf("block %d's own header bloom covers the log; the chain is not deferred", k)
	}

	one := func(t *testing.T, what string, logs []*avmtypes.Log) {
		t.Helper()
		if len(logs) != 1 || types.Address(logs[0].Address) != contract || logs[0].BlockNumber != k {
			t.Errorf("%s: got %d logs %+v, want exactly block %d's log from %v", what, len(logs), logs, k, contract)
		}
	}

	queries := func(t *testing.T) {
		for name, shape := range shapes {
			for _, rng := range []string{
				fmt.Sprintf(`"fromBlock":"%#x","toBlock":"%#x"`, k, k),
				fmt.Sprintf(`"fromBlock":"%#x","toBlock":"%#x"`, k-1, k+1),
				fmt.Sprintf(`"blockHash":"%v"`, logBlk.Hash()),
			} {
				crit := criteria(t, "{"+shape+","+rng+"}")
				logs, err := api.GetLogs(context.Background(), crit)
				if err != nil {
					t.Fatalf("getLogs %s %s: %v", name, rng, err)
				}
				one(t, "getLogs "+name+" "+rng, logs)

				id, err := api.NewFilter(crit)
				if err != nil {
					t.Fatal(err)
				}
				if logs, err = api.GetFilterLogs(context.Background(), id); err != nil {
					t.Fatalf("getFilterLogs %s %s: %v", name, rng, err)
				}
				one(t, "getFilterLogs "+name+" "+rng, logs)
				api.UninstallFilter(id)
			}
		}
	}
	t.Run("atTip", queries)

	c.Add(c.Sign(&types.Address{0xcc}, 1, nil)) // block K+1: an EIP-7708 transfer log only
	c.CommitTip()
	c.Add()
	c.CommitTip()
	t.Run("belowTip", queries)

	// Block K+1 alone holds no log of the contract.
	for name, shape := range shapes {
		logs, err := api.GetLogs(context.Background(), criteria(t, fmt.Sprintf(`{%s,"fromBlock":"%#x","toBlock":"%#x"}`, shape, k+1, k+1)))
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) != 0 {
			t.Errorf("getLogs %s [K+1,K+1]: got %+v, want none", name, logs)
		}
	}
}

// On profile 1 a follower (blocks arrive through InsertChain) delivers block
// K's log exactly once to a log subscription and to an eth_newFilter poll,
// for every filter shape, when K is committed; nothing while K is only
// imported.
func TestLogEventsProfile1Commit(t *testing.T) {
	c := core.NewP1LogChainForTest(t)
	topic := types.HexToHash("0x5eed000000000000000000000000000000000000000000000000000000000043")
	contract := crypto.CreateAddress(c.Sender, 0)
	backend := p1FilterBackend{c}
	api := filters.NewFilterAPI(backend, time.Minute)
	es := filters.NewEventSystem(backend)

	c.Add()
	c.CommitTip()
	shapes := map[string]string{
		"address":       fmt.Sprintf(`{"address":"%v"}`, contract),
		"topic0":        fmt.Sprintf(`{"topics":["%v"]}`, topic),
		"address+topic": fmt.Sprintf(`{"address":["%v"],"topics":[["%v"]]}`, contract, topic),
	}
	polls := map[string]jsonrpc.ID{}
	subs := map[string]chan []*block.Log{}
	for name, shape := range shapes {
		id, err := api.NewFilter(criteria(t, shape))
		if err != nil {
			t.Fatal(err)
		}
		polls[name] = id
		ch := make(chan []*block.Log, 8)
		sub, err := es.SubscribeLogs(criteria(t, shape), ch)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Unsubscribe)
		subs[name] = ch
	}
	count := func(t *testing.T, wantK uint64, want int) {
		t.Helper()
		time.Sleep(300 * time.Millisecond)
		for name, ch := range subs {
			n := 0
		drain:
			for {
				select {
				case logs := <-ch:
					for _, l := range logs {
						if l.Address != contract || l.BlockNumber.Uint64() != wantK {
							t.Errorf("subscription %s: unexpected log %+v", name, l)
						}
						n++
					}
				default:
					break drain
				}
			}
			if n != want {
				t.Errorf("subscription %s: %d logs, want %d", name, n, want)
			}
		}
		for name, id := range polls {
			got, err := api.GetFilterChanges(id)
			if err != nil {
				t.Fatal(err)
			}
			logs, _ := got.([]*avmtypes.Log)
			if len(logs) != want {
				t.Errorf("getFilterChanges %s: %d logs %+v, want %d", name, len(logs), logs, want)
			}
		}
	}

	logBlk, _ := c.Add(c.Sign(nil, 0, logInitcode(topic)))
	k := logBlk.Number64().Uint64()
	count(t, k, 0) // imported, not committed
	c.CommitTip()
	count(t, k, 1)
	c.Add(c.Sign(&types.Address{0xcc}, 1, nil))
	c.CommitTip()
	count(t, k, 0) // nothing again
}

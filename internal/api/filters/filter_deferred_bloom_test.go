package filters

import (
	"context"
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/params"
)

// deferredScanChain is g41ScanChain under a chain config whose headers carry
// the parent's executed values (deferred execution from genesis).
type deferredScanChain struct {
	g41ScanChain
	cfg *params.ChainConfig
}

func (c *deferredScanChain) Config() *params.ChainConfig { return c.cfg }

// deferredBloomChain builds blocks 1..3 where only block 2 has a log of addr
// with topic. Under deferred execution header N carries block N-1's bloom,
// so header 3 holds block 2's bits and header 2 holds block 1's (empty).
// Without deferral header 2 holds its own bits. tip limits the chain to
// blocks 1..tip.
func deferredBloomChain(deferred bool, tip uint64, addr types.Address, topic types.Hash) (*deferredScanChain, []*block.Header) {
	var own block.Bloom
	own.Add(addr.Bytes())
	own.Add(topic[:])
	blooms := map[uint64]block.Bloom{2: own}
	if deferred {
		blooms = map[uint64]block.Bloom{3: own}
	}
	c := &deferredScanChain{g41ScanChain: g41ScanChain{
		byNumber: map[uint64]block.IHeader{},
		byHash:   map[types.Hash]block.IHeader{},
		logs:     map[types.Hash][][]*block.Log{},
	}}
	if deferred {
		c.cfg = &params.ChainConfig{DeferredExecutionTime: big.NewInt(0)}
	}
	var headers []*block.Header
	var parent types.Hash
	for n := uint64(1); n <= tip; n++ {
		h := g41MakeHeader(n, blooms[n])
		h.ParentHash = parent
		parent = h.Hash()
		c.byNumber[n] = h
		c.byHash[h.Hash()] = h
		headers = append(headers, h)
	}
	c.logs[headers[1].Hash()] = [][]*block.Log{{g41Log(addr, 2, topic)}}
	c.current = &filterBlockStub{header: headers[len(headers)-1]}
	return c, headers
}

// Block 2's log is found by every query shape whether or not the chain
// defers execution, with block 2 below the tip and at the tip.
func TestBlockLogsDeferredBloom(t *testing.T) {
	addr, topic := g41Addr(7), g41Topic(9)
	shapes := map[string]struct {
		addrs  []types.Address
		topics [][]types.Hash
	}{
		"address":       {[]types.Address{addr}, nil},
		"topic0":        {nil, [][]types.Hash{{topic}}},
		"address+topic": {[]types.Address{addr}, [][]types.Hash{{topic}}},
	}
	for _, deferred := range []bool{false, true} {
		for _, tip := range []uint64{2, 3} {
			chain, headers := deferredBloomChain(deferred, tip, addr, topic)
			api := &g41ScanAPI{filterAPIStub: filterAPIStub{bc: chain}, db: memdb.NewTestDB(t)}
			es := &EventSystem{api: api}
			for name, sh := range shapes {
				// blockHash query: blockLogs on block 2.
				logs, err := NewBlockFilter(api, headers[1].Hash(), sh.addrs, sh.topics).Logs(context.Background())
				if err != nil || len(logs) != 1 {
					t.Errorf("deferred=%v tip=%d %s blockHash: %d logs, err %v", deferred, tip, name, len(logs), err)
				}
				// Unindexed range scan over [1, tip].
				f := NewRangeFilter(api, 1, int64(tip), sh.addrs, sh.topics)
				logs, err = f.unindexedLogs(context.Background(), tip)
				if err != nil || len(logs) != 1 {
					t.Errorf("deferred=%v tip=%d %s unindexed: %d logs, err %v", deferred, tip, name, len(logs), err)
				}
				// Light-mode subscription filter on block 2.
				if got := es.lightFilterLogs(headers[1], sh.addrs, sh.topics, false); len(got) != 1 {
					t.Errorf("deferred=%v tip=%d %s lightFilterLogs: %d logs", deferred, tip, name, len(got))
				}
			}
		}
	}
}

// The bloom gate still skips: block 1 (no logs) is never read on either
// chain, and below the tip a deferred chain gates block 2 by header 3.
func TestBlockLogsDeferredBloomStillGates(t *testing.T) {
	addr, topic := g41Addr(7), g41Topic(9)
	for _, deferred := range []bool{false, true} {
		chain, headers := deferredBloomChain(deferred, 3, addr, topic)
		// A log stored for block 1 that its bloom does not cover: a gated
		// block is skipped without reading it.
		chain.logs[headers[0].Hash()] = [][]*block.Log{{g41Log(addr, 1, topic)}}
		api := &g41ScanAPI{filterAPIStub: filterAPIStub{bc: chain}, db: memdb.NewTestDB(t)}
		f := newFilter(api, []types.Address{addr}, nil)
		logs, err := f.blockLogs(context.Background(), headers[0])
		if err != nil || len(logs) != 0 {
			t.Errorf("deferred=%v: block 1 not gated: %d logs, err %v", deferred, len(logs), err)
		}
		bloom, known := executedBloom(api, headers[1])
		if !known || !bloom.Test(addr.Bytes()) {
			t.Errorf("deferred=%v: block 2's bloom unknown or missing the address", deferred)
		}
	}
	// At the tip of a deferred chain the bloom is unknown: no gate.
	chain, headers := deferredBloomChain(true, 2, addr, topic)
	api := &g41ScanAPI{filterAPIStub: filterAPIStub{bc: chain}, db: memdb.NewTestDB(t)}
	if _, known := executedBloom(api, headers[1]); known {
		t.Error("tip of a deferred chain: bloom reported known")
	}
	// A header N+1 that is not N's child does not vouch for N.
	chain, headers = deferredBloomChain(true, 3, addr, topic)
	other := g41MakeHeader(3, block.Bloom{})
	chain.byNumber[3] = other
	api = &g41ScanAPI{filterAPIStub: filterAPIStub{bc: chain}, db: memdb.NewTestDB(t)}
	if _, known := executedBloom(api, headers[1]); known {
		t.Error("non-child header N+1 used as block N's bloom")
	}
}

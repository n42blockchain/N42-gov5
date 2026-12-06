package filters

import (
	"context"
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// coverageChain builds blocks low..tip. Every block in logBlocks holds one
// log of addr with topic; its bloom carries the log only when the block is
// in bloomBlocks (placed on header N+1 when deferred, on header N
// otherwise). Leaving a block out of bloomBlocks makes the bloom-gated scan
// skip it, so a log found there proves the index answered.
func coverageChain(deferred bool, low, tip uint64, logBlocks, bloomBlocks []uint64, addr types.Address, topic types.Hash) *deferredScanChain {
	var own block.Bloom
	own.Add(addr.Bytes())
	own.Add(topic[:])
	blooms := map[uint64]block.Bloom{}
	for _, n := range bloomBlocks {
		if deferred {
			blooms[n+1] = own
		} else {
			blooms[n] = own
		}
	}
	c := &deferredScanChain{g41ScanChain: g41ScanChain{
		byNumber: map[uint64]block.IHeader{},
		byHash:   map[types.Hash]block.IHeader{},
		logs:     map[types.Hash][][]*block.Log{},
	}}
	if deferred {
		c.cfg = &params.ChainConfig{DeferredExecutionTime: big.NewInt(0)}
	}
	has := map[uint64]bool{}
	for _, n := range logBlocks {
		has[n] = true
	}
	var parent types.Hash
	var last *block.Header
	for n := low; n <= tip; n++ {
		h := g41MakeHeader(n, blooms[n])
		h.ParentHash = parent
		parent = h.Hash()
		c.byNumber[n] = h
		c.byHash[h.Hash()] = h
		if has[n] {
			c.logs[h.Hash()] = [][]*block.Log{{g41Log(addr, n, topic)}}
		}
		last = h
	}
	c.current = &filterBlockStub{header: last}
	return c
}

// indexBlocks writes the log index rows for the given blocks and, when
// markFrom is non-zero, the coverage marker.
func indexBlocks(t *testing.T, db kv.RwDB, markFrom uint64, addr types.Address, topic types.Hash, blocks ...uint64) {
	t.Helper()
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		for _, n := range blocks {
			r := &block.Receipt{Logs: []*block.Log{g41Log(addr, n, topic)}}
			if err := rawdb.WriteLogIndex(tx, n, block.Receipts{r}); err != nil {
				return err
			}
		}
		if markFrom != 0 {
			return rawdb.MarkLogIndexedFrom(tx, markFrom)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

var coverageShapes = map[string]struct {
	addrs  func(types.Address) []types.Address
	topics func(types.Hash) [][]types.Hash
}{
	"address": {func(a types.Address) []types.Address { return []types.Address{a} }, func(types.Hash) [][]types.Hash { return nil }},
	"topic0":  {func(types.Address) []types.Address { return nil }, func(h types.Hash) [][]types.Hash { return [][]types.Hash{{h}} }},
}

func logBlockNumbers(logs []*block.Log) []uint64 {
	out := make([]uint64, 0, len(logs))
	for _, l := range logs {
		out = append(out, l.BlockNumber.Uint64())
	}
	return out
}

func equalU64(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// (1) Replay-written history: receipts without index rows and no marker.
// Address and topic0 range queries find the log through the scan. Before
// the marker an empty index bitmap was taken as "no logs" and returned [].
// (4) Run on a deferred (profile 1) and a non-deferred chain alike.
func TestLogsUnindexedHistoryNoMarker(t *testing.T) {
	addr, topic := g41Addr(7), g41Topic(9)
	for _, deferred := range []bool{false, true} {
		for name, sh := range coverageShapes {
			chain := coverageChain(deferred, 1, 4, []uint64{2}, []uint64{2}, addr, topic)
			api := &g41ScanAPI{filterAPIStub: filterAPIStub{bc: chain}, db: memdb.NewTestDB(t)}
			logs, err := NewRangeFilter(api, 1, 4, sh.addrs(addr), sh.topics(topic)).Logs(context.Background())
			if err != nil || !equalU64(logBlockNumbers(logs), []uint64{2}) {
				t.Errorf("deferred=%v %s: blocks %v, err %v; want [2]", deferred, name, logBlockNumbers(logs), err)
			}
		}
	}
}

// (2) A live chain with the marker at 1 answers from the index: block 2's
// bloom does not carry the log, so only the index can find it.
func TestLogsCoveredRangeUsesIndex(t *testing.T) {
	addr, topic := g41Addr(7), g41Topic(9)
	for _, deferred := range []bool{false, true} {
		for name, sh := range coverageShapes {
			chain := coverageChain(deferred, 1, 4, []uint64{2}, nil, addr, topic)
			db := memdb.NewTestDB(t)
			api := &g41ScanAPI{filterAPIStub: filterAPIStub{bc: chain}, db: db}
			// Without the marker the scan's bloom gate skips block 2.
			logs, err := NewRangeFilter(api, 1, 4, sh.addrs(addr), sh.topics(topic)).Logs(context.Background())
			if err != nil || len(logs) != 0 {
				t.Fatalf("deferred=%v %s: scan should be gated, got %v err %v", deferred, name, logBlockNumbers(logs), err)
			}
			indexBlocks(t, db, 1, addr, topic, 2)
			logs, err = NewRangeFilter(api, 1, 4, sh.addrs(addr), sh.topics(topic)).Logs(context.Background())
			if err != nil || !equalU64(logBlockNumbers(logs), []uint64{2}) {
				t.Errorf("deferred=%v %s: blocks %v, err %v; want [2] from the index", deferred, name, logBlockNumbers(logs), err)
			}
		}
	}
}

// (3) A range spanning the marker: block 2 below it is found by the scan
// (its bloom carries the log, the index does not), block 5 above it only by
// the index (its bloom does not). Each is returned once, in order.
func TestLogsRangeSpanningMarker(t *testing.T) {
	addr, topic := g41Addr(7), g41Topic(9)
	for _, deferred := range []bool{false, true} {
		for name, sh := range coverageShapes {
			chain := coverageChain(deferred, 1, 6, []uint64{2, 5}, []uint64{2}, addr, topic)
			db := memdb.NewTestDB(t)
			indexBlocks(t, db, 4, addr, topic, 5)
			api := &g41ScanAPI{filterAPIStub: filterAPIStub{bc: chain}, db: db}
			logs, err := NewRangeFilter(api, 1, 6, sh.addrs(addr), sh.topics(topic)).Logs(context.Background())
			if err != nil || !equalU64(logBlockNumbers(logs), []uint64{2, 5}) {
				t.Errorf("deferred=%v %s: blocks %v, err %v; want [2 5]", deferred, name, logBlockNumbers(logs), err)
			}
			// Starting at the marker and ending below it.
			logs, err = NewRangeFilter(api, 4, 6, sh.addrs(addr), sh.topics(topic)).Logs(context.Background())
			if err != nil || !equalU64(logBlockNumbers(logs), []uint64{5}) {
				t.Errorf("deferred=%v %s [4,6]: blocks %v, err %v; want [5]", deferred, name, logBlockNumbers(logs), err)
			}
			logs, err = NewRangeFilter(api, 1, 3, sh.addrs(addr), sh.topics(topic)).Logs(context.Background())
			if err != nil || !equalU64(logBlockNumbers(logs), []uint64{2}) {
				t.Errorf("deferred=%v %s [1,3]: blocks %v, err %v; want [2]", deferred, name, logBlockNumbers(logs), err)
			}
		}
		// A criteria-free query scans both halves.
		chain := coverageChain(deferred, 1, 6, []uint64{2, 5}, []uint64{2, 5}, addr, topic)
		db := memdb.NewTestDB(t)
		indexBlocks(t, db, 4, addr, topic, 5)
		api := &g41ScanAPI{filterAPIStub: filterAPIStub{bc: chain}, db: db}
		logs, err := NewRangeFilter(api, 1, 6, nil, nil).Logs(context.Background())
		if err != nil || !equalU64(logBlockNumbers(logs), []uint64{2, 5}) {
			t.Errorf("deferred=%v no criteria: blocks %v, err %v; want [2 5]", deferred, logBlockNumbers(logs), err)
		}
	}
}

// (5) A snapshot-installed node with pivot P=9: headers 7..9 (the kept
// ancestors), no receipts at or below P, marker P+1=10 from its first live
// block. The filter itself answers a range reaching below the kept headers
// with the "block N unavailable" error, and a range over the kept headers
// with no logs (there are no receipts to read). Through the RPC,
// FilterAPI.GetLogs rejects any fromBlock below P+1 earlier, with -32010
// "block below the snapshot" (LogsRangeGate).
func TestLogsSnapshotNodeBelowPivot(t *testing.T) {
	addr, topic := g41Addr(7), g41Topic(9)
	chain := coverageChain(true, 7, 12, []uint64{11}, []uint64{8, 11}, addr, topic)
	db := memdb.NewTestDB(t)
	indexBlocks(t, db, 10, addr, topic, 11)
	api := &g41ScanAPI{filterAPIStub: filterAPIStub{bc: chain}, db: db}
	if _, err := NewRangeFilter(api, 1, 12, []types.Address{addr}, nil).Logs(context.Background()); err == nil {
		t.Error("range below the kept headers: want the unavailable-block error")
	}
	logs, err := NewRangeFilter(api, 7, 12, []types.Address{addr}, nil).Logs(context.Background())
	if err != nil || !equalU64(logBlockNumbers(logs), []uint64{11}) {
		t.Errorf("range over kept headers: blocks %v, err %v; want [11]", logBlockNumbers(logs), err)
	}
}

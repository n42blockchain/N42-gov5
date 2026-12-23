package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/api/filters"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

func bn(n int64) jsonrpc.BlockNumber { return jsonrpc.BlockNumber(n) }

func requireBelow(t *testing.T, err error, requested, number, stateFrom, headersFrom string) {
	t.Helper()
	require.Error(t, err)
	var rpcErr jsonrpc.Error
	require.True(t, errors.As(err, &rpcErr), "not a jsonrpc error: %v", err)
	require.Equal(t, -32010, rpcErr.ErrorCode())
	require.Equal(t, "block below the snapshot", err.Error())
	de, ok := err.(jsonrpc.DataError)
	require.True(t, ok)
	require.Equal(t, map[string]string{
		"requested": requested, "lowestAvailableBlock": number, "stateFrom": stateFrom, "headersFrom": headersFrom,
	}, de.ErrorData())
}

func TestResolveAvailableGenesisSynced(t *testing.T) {
	var b rawdb.SnapshotBounds
	for _, kind := range []availKind{kindHeader, kindBlock, kindState, kindLogs} {
		for _, n := range []int64{0, 1, 5000, -1, -2} {
			got, err := resolveAvailable(b, kind, bn(n))
			require.NoError(t, err)
			require.Equal(t, bn(n), got)
		}
		got, err := resolveAvailable(b, kind, jsonrpc.EarliestTagBlockNumber)
		require.NoError(t, err)
		require.Equal(t, jsonrpc.EarliestBlockNumber, got)
	}
}

func TestResolveAvailableSnapshot(t *testing.T) {
	for _, c := range []struct {
		pivot       uint64
		headersFrom uint64
	}{{1000, 745}, {100, 1}} {
		b := rawdb.SnapshotBoundsFor(c.pivot, types.Hash{7})
		low := map[availKind]uint64{kindHeader: c.headersFrom, kindBlock: c.pivot + 1, kindState: c.pivot, kindLogs: c.pivot + 1}
		for kind, l := range low {
			// earliest maps to the kind's lowest block
			got, err := resolveAvailable(b, kind, jsonrpc.EarliestTagBlockNumber)
			require.NoError(t, err)
			require.Equal(t, bn(int64(l)), got)
			// the bound itself and above pass; named tags pass through
			for _, n := range []int64{int64(l), int64(l) + 1, -1, -2, -3, -4} {
				got, err := resolveAvailable(b, kind, bn(n))
				require.NoError(t, err)
				require.Equal(t, bn(n), got)
			}
			// one below fails with the full data
			if l > 1 {
				_, err = resolveAvailable(b, kind, bn(int64(l)-1))
				requireBelow(t, err, hexU(l-1), hexU(c.pivot+1), hexU(c.pivot), hexU(c.headersFrom))
			}
		}
		// block 0: genesis is stored for real for headers and blocks only
		for _, kind := range []availKind{kindHeader, kindBlock} {
			_, err := resolveAvailable(b, kind, bn(0))
			require.NoError(t, err)
		}
		for _, kind := range []availKind{kindState, kindLogs} {
			_, err := resolveAvailable(b, kind, bn(0))
			requireBelow(t, err, "0x0", hexU(c.pivot+1), hexU(c.pivot), hexU(c.headersFrom))
		}
	}
}

func hexU(n uint64) string { return "0x" + new(big.Int).SetUint64(n).Text(16) }

func TestResolveAvailableOrHashLeavesHashes(t *testing.T) {
	b := rawdb.SnapshotBoundsFor(1000, types.Hash{})
	sel := jsonrpc.BlockNumberOrHashWithHash(types.Hash{1}, false)
	got, err := resolveAvailableOrHash(b, kindBlock, sel)
	require.NoError(t, err)
	require.Equal(t, sel, got)
}

// markSnapshot writes the pivot marker for a test database.
func markSnapshot(t *testing.T, db kv.RwDB, pivot uint64, next types.Hash) {
	t.Helper()
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteSnapshotPivot(tx, pivot, next)
	}))
}

func TestLowestAvailableBlockRPC(t *testing.T) {
	fx := apiXBuildChainFixture(t)
	t.Cleanup(func() { fx.Chain.Close() })
	api := apiXNewAPIForFixture(fx)
	c := NewConsensusAPI(api)

	// genesis-synced: 0/0/0 and the genesis hash, never a zero hash
	res, err := c.LowestAvailableBlock(context.Background())
	require.NoError(t, err)
	require.Equal(t, fx.Genesis.Hash(), res.Hash)
	require.NotEqual(t, types.Hash{}, res.Hash)
	raw, _ := json.Marshal(res)
	var m map[string]string
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, "0x0", m["number"])
	require.Equal(t, "0x0", m["stateFrom"])
	require.Equal(t, "0x0", m["headersFrom"])
	require.Equal(t, fx.Genesis.Hash().Hex(), m["hash"])

	next := types.Hash{0xab}
	markSnapshot(t, fx.DB, 1000, next)
	res, err = c.LowestAvailableBlock(context.Background())
	require.NoError(t, err)
	raw, _ = json.Marshal(res)
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, "0x3e9", m["number"])
	require.Equal(t, "0x3e8", m["stateFrom"])
	require.Equal(t, "0x2e9", m["headersFrom"])
	require.Equal(t, next.Hex(), m["hash"])
}

func TestSnapshotRPCHandlers(t *testing.T) {
	jsonrpc.SetEarliestTagDistinct(true)
	t.Cleanup(func() { jsonrpc.SetEarliestTagDistinct(false) })
	fx := apiXBuildChainFixture(t)
	t.Cleanup(func() { fx.Chain.Close() })
	api := apiXNewAPIForFixture(fx)
	bca := NewBlockChainAPI(api)
	dbg := NewDebugAPI(api)
	ctx := context.Background()
	addr := avmcommon.Address(fx.Senders[0])
	head := int64(len(fx.Blocks))
	require.Greater(t, head, int64(4))

	// P=3: block 4.. have bodies, state from 3, headers from 1.
	markSnapshot(t, fx.DB, 3, fx.Blocks[3].Hash())

	// eth_getBlockByNumber: below, at, above, earliest, block 0
	_, err := bca.GetBlockByNumber(ctx, bn(2), false)
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	r, err := bca.GetBlockByNumber(ctx, bn(4), false)
	require.NoError(t, err)
	require.Equal(t, rpcHashOf(t, fx, fx.Blocks[3]), hashOf(t, r))
	r, err = bca.GetBlockByNumber(ctx, jsonrpc.EarliestTagBlockNumber, false)
	require.NoError(t, err)
	require.Equal(t, rpcHashOf(t, fx, fx.Blocks[3]), hashOf(t, r), "earliest is number (P+1) for blocks")
	r, err = bca.GetBlockByNumber(ctx, bn(0), false)
	require.NoError(t, err)
	require.Equal(t, rpcHashOf(t, fx, fx.Genesis), hashOf(t, r), "block 0 is the real genesis")

	// by hash below the window is null, not an error
	r, err = bca.GetBlockByHash(ctx, avmcommon.Hash{0xde, 0xad}, false)
	require.NoError(t, err)
	require.Nil(t, r)
	require.Nil(t, bca.GetHeaderByHash(ctx, types.Hash{0xde, 0xad}))

	// eth_getBalance: state from P=3
	_, err = bca.GetBalance(ctx, addr, jsonrpc.BlockNumberOrHashWithNumber(1))
	requireBelow(t, err, "0x1", "0x4", "0x3", "0x1")
	_, err = bca.GetBalance(ctx, addr, jsonrpc.BlockNumberOrHashWithNumber(3))
	require.NoError(t, err)
	_, err = bca.GetBalance(ctx, addr, jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.EarliestTagBlockNumber))
	require.NoError(t, err, "earliest is stateFrom for state reads")
	_, err = bca.GetBalance(ctx, addr, jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber))
	require.NoError(t, err)
	_, err = bca.GetBalance(ctx, addr, jsonrpc.BlockNumberOrHashWithNumber(0))
	requireBelow(t, err, "0x0", "0x4", "0x3", "0x1")

	// the same by hash: the headers below the first state are stored
	byHash := func(i int) jsonrpc.BlockNumberOrHash {
		return jsonrpc.BlockNumberOrHashWithHash(fx.Blocks[i-1].Hash(), false)
	}
	_, err = bca.GetBalance(ctx, addr, byHash(2))
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	_, err = bca.GetBalance(ctx, addr, byHash(3))
	require.NoError(t, err)
	_, err = bca.GetProof(ctx, types.Address(addr), nil, byHash(2))
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	_, _, err = api.stateAfter(ctx, fx.Blocks[1].Hash())
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	_, err = dbg.TraceCall(ctx, TransactionArgs{}, byHash(2), nil)
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	_, err = dbg.TraceBlockByHash(ctx, fx.Blocks[2].Hash(), nil) // block 3 runs on the state after 2
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	require.NotEmpty(t, fx.Blocks[2].Transactions())
	_, err = NewOtterscanAPI(api).HasCode(ctx, types.Address(addr), byHash(2))
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	_, err = bca.BatchGetBalance(ctx, []types.Address{types.Address(addr)}, byHash(2))
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	_, err = bca.BatchGetCode(ctx, []types.Address{types.Address(addr)}, byHash(2))
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")

	// StateAtBlock serves the debug_trace methods of internal/tracers
	roTx, err := fx.DB.BeginRo(ctx)
	require.NoError(t, err)
	_, errGenesis := api.StateAtBlock(ctx, roTx, fx.Genesis)
	_, errBelow := api.StateAtBlock(ctx, roTx, fx.Blocks[1])
	_, err = api.StateAtBlock(ctx, roTx, fx.Blocks[2])
	roTx.Rollback()
	require.NoError(t, err)
	requireBelow(t, errGenesis, "0x0", "0x4", "0x3", "0x1")
	requireBelow(t, errBelow, "0x2", "0x4", "0x3", "0x1")

	// eth_getLogs: fromBlock 0 fails, earliest is P+1
	fa := filters.NewFilterAPI(api, time.Minute)
	t.Cleanup(func() { fa.Close() })
	_, err = fa.GetLogs(ctx, filters.FilterCriteria{FromBlock: big.NewInt(0)})
	requireBelow(t, err, "0x0", "0x4", "0x3", "0x1")
	_, err = fa.GetLogs(ctx, filters.FilterCriteria{FromBlock: big.NewInt(int64(jsonrpc.EarliestTagBlockNumber))})
	require.NoError(t, err)
	_, err = fa.GetLogs(ctx, filters.FilterCriteria{FromBlock: big.NewInt(4)})
	require.NoError(t, err)

	// headers: P=3 means headersFrom 1; block 0 is the genesis header
	h, err := bca.GetHeaderByNumber(ctx, bn(1))
	require.NoError(t, err)
	require.Equal(t, rpcHashOf(t, fx, fx.Blocks[0]), hashOf(t, h))
	h, err = bca.GetHeaderByNumber(ctx, bn(0))
	require.NoError(t, err)
	require.Equal(t, rpcHashOf(t, fx, fx.Genesis), hashOf(t, h))
	raw, err := dbg.GetRawHeader(ctx, jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.EarliestTagBlockNumber))
	require.NoError(t, err)
	require.NotEmpty(t, raw)

	// P=1000: header-only window 745..1000 serves real headers, below fails
	markSnapshot(t, fx.DB, 1000, types.Hash{9})
	require.NoError(t, fx.DB.Update(ctx, func(tx kv.RwTx) error {
		for _, n := range []uint64{745, 746} {
			hd := &block.Header{Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), Extra: []byte{byte(n)}}
			rawdb.WriteHeader(tx, hd)
			if err := rawdb.WriteCanonicalHash(tx, hd.Hash(), n); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err = bca.GetHeaderByNumber(ctx, bn(744))
	requireBelow(t, err, "0x2e8", "0x3e9", "0x3e8", "0x2e9")
	h, err = bca.GetHeaderByNumber(ctx, bn(745))
	require.NoError(t, err)
	require.NotNil(t, h)
	h2, err := bca.GetHeaderByNumber(ctx, jsonrpc.EarliestTagBlockNumber)
	require.NoError(t, err)
	require.Equal(t, hashOf(t, h), hashOf(t, h2), "earliest is headersFrom for headers")
	_, err = bca.GetBlockByNumber(ctx, bn(746), false)
	requireBelow(t, err, "0x2ea", "0x3e9", "0x3e8", "0x2e9")
	_, err = dbg.GetRawHeader(ctx, jsonrpc.BlockNumberOrHashWithNumber(744))
	requireBelow(t, err, "0x2e8", "0x3e9", "0x3e8", "0x2e9")
	_, err = dbg.GetBlockRlp(ctx, 5)
	requireBelow(t, err, "0x5", "0x3e9", "0x3e8", "0x2e9")
	_, err = dbg.TraceBlockByNumber(ctx, bn(5), nil)
	requireBelow(t, err, "0x5", "0x3e9", "0x3e8", "0x2e9")
}

func hashOf(t *testing.T, m map[string]interface{}) string {
	t.Helper()
	require.NotNil(t, m)
	h, ok := m["hash"].(avmcommon.Hash)
	require.True(t, ok, "hash field %T", m["hash"])
	return types.Hash(h).Hex()
}

// rpcHashOf is the hash the RPC layer reports for blk.
func rpcHashOf(t *testing.T, fx *apiXChainFixture, blk *block.Block) string {
	t.Helper()
	return hashOf(t, RPCMarshalHeader(blk.Header(), fx.Config))
}

// TestSnapshotGetLogsBlockHash: a blockHash query names a block by hash, so
// the range gate has to run on the resolved header's number. A hash in the
// header-only window below the pivot is -32010 (not a silent []), as is
// genesis; P+1 and later answer normally; a genesis-synced node is unchanged.
func TestSnapshotGetLogsBlockHash(t *testing.T) {
	fx := apiXBuildChainFixture(t)
	t.Cleanup(func() { fx.Chain.Close() })
	api := apiXNewAPIForFixture(fx)
	ctx := context.Background()
	require.Greater(t, len(fx.Blocks), 4)
	fa := filters.NewFilterAPI(api, time.Minute)
	t.Cleanup(func() { fa.Close() })

	byHash := func(h types.Hash) filters.FilterCriteria { return filters.FilterCriteria{BlockHash: h} }
	below := fx.Blocks[1].Hash() // block 2
	at := fx.Blocks[3].Hash()    // block 4 = P+1

	// genesis-synced: every stored block answers, genesis included
	for _, h := range []types.Hash{fx.Genesis.Hash(), below, at} {
		logs, err := fa.GetLogs(ctx, byHash(h))
		require.NoError(t, err)
		require.NotNil(t, logs)
	}

	// P=3: block 4.. have bodies, state from 3, headers from 1.
	markSnapshot(t, fx.DB, 3, at)
	_, err := fa.GetLogs(ctx, byHash(below))
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	_, err = fa.GetLogs(ctx, byHash(fx.Blocks[2].Hash())) // block 3 = P
	requireBelow(t, err, "0x3", "0x4", "0x3", "0x1")
	_, err = fa.GetLogs(ctx, byHash(fx.Genesis.Hash()))
	requireBelow(t, err, "0x0", "0x4", "0x3", "0x1")
	for _, blk := range fx.Blocks[3:] {
		logs, err := fa.GetLogs(ctx, byHash(blk.Hash()))
		require.NoError(t, err, "block %d", blk.Number64().Uint64())
		require.NotNil(t, logs)
	}
	// an unknown hash still reports the unknown block, not -32010
	_, err = fa.GetLogs(ctx, byHash(types.Hash{0xde, 0xad}))
	require.EqualError(t, err, "unknown block")

	// eth_newFilter{blockHash} installs; eth_getFilterLogs is gated the same way
	id, err := fa.NewFilter(byHash(below))
	require.NoError(t, err)
	_, err = fa.GetFilterLogs(ctx, id)
	requireBelow(t, err, "0x2", "0x4", "0x3", "0x1")
	require.True(t, fa.UninstallFilter(id))
	id, err = fa.NewFilter(byHash(at))
	require.NoError(t, err)
	logs, err := fa.GetFilterLogs(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, logs)
	require.True(t, fa.UninstallFilter(id))
}

// A marker that cannot be read opens no gate.
func TestUnreadableSnapshotMarkerIsAnError(t *testing.T) {
	fx := apiXBuildChainFixture(t)
	t.Cleanup(func() { fx.Chain.Close() })
	markSnapshot(t, fx.DB, 3, fx.Blocks[3].Hash())
	require.NoError(t, fx.DB.Update(context.Background(), func(tx kv.RwTx) error {
		c, err := tx.Cursor(modules.DatabaseInfo)
		if err != nil {
			return err
		}
		defer c.Close()
		for k, v, err := c.First(); k != nil; k, v, err = c.Next() {
			if err != nil {
				return err
			}
			if len(v) == 40 && bytes.HasSuffix(v, fx.Blocks[3].Hash().Bytes()) {
				return tx.Put(modules.DatabaseInfo, bytes.Clone(k), v[:39])
			}
		}
		return errors.New("no marker")
	}))
	api := apiXNewAPIForFixture(fx)
	bca := NewBlockChainAPI(api)
	addr := avmcommon.Address(fx.Senders[0])
	_, err := bca.GetBalance(context.Background(), addr, jsonrpc.BlockNumberOrHashWithNumber(1))
	require.Error(t, err)
	_, err = bca.GetHeaderByNumber(context.Background(), 1)
	require.Error(t, err)
	_, err = api.LogsRangeGate(0)
	require.Error(t, err)
}

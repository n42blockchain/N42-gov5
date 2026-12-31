// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"context"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// growingPool is a pool that takes transactions while payloads are built.
type growingPool struct {
	mockEngineTxPool
	mu    sync.Mutex
	from  types.Address
	txs   []*transaction.Transaction
	reads int
}

func (p *growingPool) Pending(bool) map[types.Address][]*transaction.Transaction {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	return map[types.Address][]*transaction.Transaction{p.from: p.txs[:len(p.txs):len(p.txs)]}
}

func (p *growingPool) add(txs ...*transaction.Transaction) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.txs = append(p.txs, txs...)
}

func (p *growingPool) readCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

// newUpdateNode returns a node, its pool and count signed transfers.
func newUpdateNode(t *testing.T, ethEL bool, count int) (*branchNode, *growingPool, []*transaction.Transaction) {
	t.Helper()
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevTables })
	zero := big.NewInt(0)
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1), Consensus: params.Faker, HomesteadBlock: zero, TangerineWhistleBlock: zero,
		SpuriousDragonBlock: zero, ByzantiumBlock: zero, ConstantinopleBlock: zero, PetersburgBlock: zero,
		IstanbulBlock: zero, BerlinBlock: zero, LondonBlock: zero,
	}
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	pool := &growingPool{from: crypto.PubkeyToAddress(key.PublicKey)}
	n := newBranchNode(t, cfg, conf.GenesisAlloc{pool.from: {Balance: "0x3635c9adc5dea00000"}}, ethEL)
	n.api.txspool = pool
	txs := make([]*transaction.Transaction, count)
	for i := range txs {
		to := types.Address{0xaa, byte(i >> 8), byte(i)}
		txs[i], err = transaction.SignTx(transaction.NewTransaction(uint64(i), pool.from, &to, uint256.NewInt(1), 21000, uint256.NewInt(1_000_000_000), nil),
			transaction.NewLondonSigner(cfg.ChainID), key)
		require.NoError(t, err)
	}
	return n, pool, txs
}

func (n *branchNode) start(t *testing.T, head types.Hash, time uint64, seed byte) PayloadID {
	t.Helper()
	resp, err := n.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: head}, &PayloadAttributesV1{
		Timestamp: hexutil.Uint64(time), PrevRandao: types.Hash{seed}, SuggestedFeeRecipient: types.Address{0xfe},
	})
	require.NoError(t, err)
	require.NotNil(t, resp.PayloadID)
	return *resp.PayloadID
}

func (n *branchNode) fetch(t *testing.T, id PayloadID) *ExecutionPayloadV1 {
	t.Helper()
	payload, err := n.engine.GetPayloadV1(context.Background(), id)
	require.NoError(t, err)
	return payload
}

// stored is the length of a payload that is read without being fetched.
func (n *branchNode) stored(id PayloadID) int {
	o := n.api.engineOverlay
	o.mu.RLock()
	defer o.mu.RUnlock()
	return len(o.builtPayloads[id].v1.Transactions)
}

func (n *branchNode) open() int {
	o := n.api.engineOverlay
	o.mu.RLock()
	defer o.mu.RUnlock()
	return len(o.openPayloads)
}

// TestPayloadTakesLaterTransactions: transactions that arrive after
// forkchoiceUpdated are in both of two payloads, and a fetched one is final.
func TestPayloadTakesLaterTransactions(t *testing.T) {
	n, pool, txs := newUpdateNode(t, true, 3)
	pool.add(txs[0])
	a, b := n.start(t, n.genesis, 2, 1), n.start(t, n.genesis, 2, 2)
	require.NotEqual(t, a, b)
	require.Equal(t, 1, n.stored(a))
	pool.add(txs[1])
	require.Eventually(t, func() bool { return n.stored(a) == 2 && n.stored(b) == 2 }, 8*time.Second, 10*time.Millisecond)
	first := n.fetch(t, a)
	require.Len(t, first.Transactions, 2)
	pool.add(txs[2])
	require.Eventually(t, func() bool { return n.stored(b) == 3 }, 8*time.Second, 10*time.Millisecond)
	require.Equal(t, first, n.fetch(t, a))
	n.requireValid(t, first)
	n.requireValid(t, n.fetch(t, b))
	require.Zero(t, n.open())
}

// TestPayloadUpdateNeedsAChangedPool: without a new transaction the pool is
// read once per round and nothing is built.
func TestPayloadUpdateNeedsAChangedPool(t *testing.T) {
	n, pool, txs := newUpdateNode(t, true, 1)
	pool.add(txs[0])
	id := n.start(t, n.genesis, 2, 1)
	before := pool.readCount()
	built := n.api.engineOverlay.builtPayloadForTest(id)
	time.Sleep(2*payloadUpdateInterval + payloadUpdateInterval/2)
	require.Equal(t, before+2, pool.readCount())
	require.Same(t, built, n.api.engineOverlay.builtPayloadForTest(id))
	n.fetch(t, id)
	time.Sleep(payloadUpdateInterval + payloadUpdateInterval/2)
	require.Equal(t, before+2, pool.readCount())
}

func (o *engineOverlay) builtPayloadForTest(id PayloadID) *engineBuiltPayload {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.builtPayloads[id]
}

// TestPayloadUpdateEndsWhenTheHeadMoves: the payload stays as it was.
func TestPayloadUpdateEndsWhenTheHeadMoves(t *testing.T) {
	n, pool, txs := newUpdateNode(t, true, 2)
	pool.add(txs[0])
	id, other := n.start(t, n.genesis, 2, 1), n.start(t, n.genesis, 2, 2)
	next := n.fetch(t, other)
	n.requireValid(t, next)
	resp, err := n.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: next.BlockHash}, nil)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, resp.PayloadStatus.Status)
	pool.add(txs[1])
	require.Eventually(t, func() bool { return n.open() == 0 }, 8*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, n.stored(id))
}

// TestPayloadWithoutAdapterIsBuiltOnce: the own chain's node builds a payload
// at forkchoiceUpdated only.
func TestPayloadWithoutAdapterIsBuiltOnce(t *testing.T) {
	n, pool, txs := newUpdateNode(t, false, 2)
	pool.add(txs[0])
	id := n.start(t, n.genesis, 2, 1)
	pool.add(txs[1])
	reads := pool.readCount()
	time.Sleep(payloadUpdateInterval + payloadUpdateInterval/2)
	require.Equal(t, reads, pool.readCount())
	require.Len(t, n.fetch(t, id).Transactions, 1)
}

// TestImprovePayload: only an open payload changes, and only for a greater value.
func TestImprovePayload(t *testing.T) {
	o, id := newEngineOverlay(), PayloadID{1}
	worth := func(v int64) *engineBuiltPayload { return &engineBuiltPayload{blockValue: big.NewInt(v)} }
	old, better := worth(5), worth(6)
	round := o.storeBuiltPayload(id, old)
	require.True(t, o.improvePayload(id, round, worth(5)))
	require.Same(t, old, o.builtPayloadForTest(id))
	require.True(t, o.improvePayload(id, round, better))
	require.Same(t, better, o.builtPayloadForTest(id))
	again := o.storeBuiltPayload(id, old)
	require.False(t, o.improvePayload(id, round, better)) // an updater of the earlier round
	o.closePayload(id, round)
	require.True(t, o.payloadOpen(id, again))
	require.Same(t, old, o.builtPayload(id))
	require.False(t, o.improvePayload(id, again, better))
}

// TestImportDuringPayloadUpdate: an import that comes during a rebuild ends
// it, and the payload is built again later.
func TestImportDuringPayloadUpdate(t *testing.T) {
	n, pool, txs := newUpdateNode(t, true, 1400)
	pool.add(txs[0])
	child := n.fetch(t, n.start(t, n.genesis, 2, 2))
	id := n.start(t, n.genesis, 2, 1)
	reads := pool.readCount()
	pool.add(txs[1:]...)
	// The updater reads the pool for its mark, then for the build.
	require.Eventually(t, func() bool { return pool.readCount() >= reads+2 }, 8*time.Second, 100*time.Microsecond)
	n.requireValid(t, child)
	require.Eventually(t, func() bool { return n.stored(id) == 1400 }, 8*time.Second, 10*time.Millisecond)
	n.requireValid(t, n.fetch(t, id))
}

// TestPayloadUpdateGivesWay asks for the write transaction at many moments of
// a build that must give way. The log has the longest wait.
func TestPayloadUpdateGivesWay(t *testing.T) {
	n, pool, txs := newUpdateNode(t, true, 1400)
	pool.add(txs...)
	overlay := n.api.engineOverlay
	head := n.engine.currentHead()
	attrs := &PayloadAttributesV1{Timestamp: 2, SuggestedFeeRecipient: types.Address{0xfe}}
	stopped := 0
	updater := *n.engine
	updater.updateStopped = func() bool { return overlay.holds.Load() > 0 }
	began := time.Now()
	require.NotNil(t, updater.buildExecutionPayloadStateful(head, n.genesis, attrs, nil, nil))
	whole := time.Since(began)
	var longest time.Duration
	const steps = 40
	for i := range steps {
		done := make(chan bool)
		go func() { done <- updater.buildExecutionPayloadStateful(head, n.genesis, attrs, nil, nil) == nil }()
		time.Sleep(whole * time.Duration(i) / steps)
		release := n.engine.holdPayloadUpdates()
		began := time.Now()
		tx, err := n.db.BeginRw(context.Background())
		require.NoError(t, err)
		longest = max(longest, time.Since(began))
		tx.Rollback()
		if <-done {
			stopped++
		}
		release()
	}
	require.NotZero(t, stopped)
	t.Logf("a whole build takes %v; the longest wait was %v; %d of %d builds gave way", whole, longest, stopped, steps)
}

// TestCloseDuringPayloadUpdate: the database closes during a rebuild.
func TestCloseDuringPayloadUpdate(t *testing.T) {
	n, pool, txs := newUpdateNode(t, true, 1400)
	pool.add(txs[0])
	id := n.start(t, n.genesis, 2, 1)
	pool.add(txs[1:]...)
	reads := pool.readCount()
	require.Eventually(t, func() bool { return pool.readCount() >= reads+2 }, 8*time.Second, 100*time.Microsecond)
	closed := make(chan struct{})
	go func() { n.db.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the database does not close")
	}
	time.Sleep(payloadUpdateInterval + payloadUpdateInterval/2)
	require.NotEmpty(t, n.fetch(t, id).Transactions)
}

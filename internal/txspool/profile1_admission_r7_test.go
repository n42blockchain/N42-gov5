// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"context"
	"crypto/ecdsa"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/params"
)

const (
	r7UnprotectedMsg = "legacy transaction without chain id is not includable on Profile 1"
	r7SenderCodeMsg  = "sender with code or delegation is not includable on Profile 1"
)

func r7Signed(t *testing.T, cfg *params.ChainConfig, key *ecdsa.PrivateKey, nonce uint64, protected bool) *transaction.Transaction {
	t.Helper()
	to := types.Address{0x01}
	tx := transaction.NewTx(&transaction.LegacyTx{Nonce: nonce, GasPrice: uint256.NewInt(10), Gas: 21000, To: &to, Value: uint256.NewInt(1)})
	var signer transaction.Signer = transaction.HomesteadSigner{}
	if protected {
		signer = transaction.LatestSignerForChainID(cfg.ChainID)
	}
	signed, err := transaction.SignTx(tx, signer, key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func r7Configs() (p1, off *params.ChainConfig) {
	o := *params.TestChainConfig
	p := o
	p.N42Profile = params.N42Profile1
	return &p, &o
}

func r7ValidationPool(cfg *params.ChainConfig, from types.Address) *TxsPool {
	pool := g49NewValidationPool()
	pool.chainconfig = cfg
	pool.currentState.(*mockReadState).balances[from] = new(uint256.Int).Lsh(uint256.NewInt(1), 100)
	return pool
}

func TestValidateTx_Profile1UnprotectedLegacyText(t *testing.T) {
	p1, off := r7Configs()
	key, from := generateTestKey()
	tx := r7Signed(t, p1, key, 0, false)
	tx.SetFrom(from)
	err := r7ValidationPool(p1, from).validateTx(tx, true, nil)
	if err == nil || err.Error() != r7UnprotectedMsg {
		t.Fatalf("profile 1: err = %v, want %q", err, r7UnprotectedMsg)
	}
	if err := r7ValidationPool(off, from).validateTx(tx, true, nil); err != nil {
		t.Fatalf("off profile 1: unprotected legacy refused: %v", err)
	}
}

func TestValidateTx_Profile1SenderWithCode(t *testing.T) {
	p1, off := r7Configs()
	for name, code := range map[string][]byte{
		"delegation": append([]byte{0xef, 0x01, 0x00}, make([]byte, 20)...),
		"contract":   {0x60, 0x00},
	} {
		t.Run(name, func(t *testing.T) {
			key, from := generateTestKey()
			tx := r7Signed(t, p1, key, 0, true)
			tx.SetFrom(from)
			pool := r7ValidationPool(p1, from)
			pool.currentState.(*mockReadState).codes[from] = code
			err := pool.validateTx(tx, true, nil)
			if err == nil || err.Error() != r7SenderCodeMsg {
				t.Fatalf("profile 1: err = %v, want %q", err, r7SenderCodeMsg)
			}
			// Off Profile 1 the old rules stand: the first in-flight tx of a
			// delegated account is admitted.
			offPool := r7ValidationPool(off, from)
			offPool.currentState.(*mockReadState).codes[from] = code
			if err := offPool.validateTx(tx, true, nil); err == ErrProfile1SenderCode {
				t.Fatalf("off profile 1: refused with the profile 1 error")
			}
		})
	}
}

// r7Pool builds a real pool on a Profile 1 chain stub whose state reads come
// from a mock, and returns it with the current block and the mock.
func r7Pool(t *testing.T) (*TxsPool, *txpoolBlockStub, *mockReadState, *p1ChainStub) {
	t.Helper()
	p1, _ := r7Configs()
	current := &txpoolBlockStub{
		header:   &txpoolHeaderStub{number: uint256.NewInt(1), hash: types.HexToHash("0x1")},
		body:     &txpoolBodyStub{},
		gasLimit: 30_000_000,
	}
	stub := &p1ChainStub{
		g49ConstructableChainStub: g49ConstructableChainStub{
			txpoolChainStub: txpoolChainStub{current: current, blocks: map[types.Hash]block.IBlock{}},
			db:              memdb.NewTestPoolDB(t),
		},
		cfg: p1,
	}
	cfg := DefaultTxPoolConfig
	cfg.DynamicSizing = false
	cfg.NoLocals = true
	ipool, err := NewTxsPoolWithConfig(context.Background(), stub, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ipool.Stop() })
	pool := ipool.(*TxsPool)
	st := newMockReadState()
	pool.mu.Lock()
	pool.currentState = st
	pool.pendingNonces = newTxNoncer(st)
	pool.mu.Unlock()
	return pool, current, st, stub
}

func r7Reset(pool *TxsPool, oldB, newB block.IBlock) {
	done := make(chan struct{})
	pool.runReorg(done, &txspoolResetRequest{oldBlock: oldB, newBlock: newB}, nil, map[types.Address]*txsSortedMap{})
	<-done
}

func r7Gone(t *testing.T, pool *TxsPool, hashes ...types.Hash) {
	t.Helper()
	for _, h := range hashes {
		if pool.Has(h) || pool.GetTx(h) != nil {
			t.Fatalf("tx %x still found in the pool", h)
		}
	}
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	if len(pool.pending) != 0 || len(pool.queue) != 0 {
		t.Fatalf("pending=%d queue=%d, want both empty", len(pool.pending), len(pool.queue))
	}
}

var r7Designator = append([]byte{0xef, 0x01, 0x00}, make([]byte, 20)...)

// A delegation for a pooled sender lands in a new block: its pending and
// queued transactions leave the pool on that reset, not before.
func TestReset_Profile1EvictsAuthorityThatGotCode(t *testing.T) {
	pool, current, st, _ := r7Pool(t)
	p1, _ := r7Configs()
	key, from := generateTestKey()
	st.balances[from] = new(uint256.Int).Lsh(uint256.NewInt(1), 100)
	other, otherFrom := generateTestKey()
	st.balances[otherFrom] = new(uint256.Int).Lsh(uint256.NewInt(1), 100)

	pend := r7Signed(t, p1, key, 0, true)
	queued := r7Signed(t, p1, key, 5, true)
	keep := r7Signed(t, p1, other, 0, true)
	for _, tx := range []*transaction.Transaction{pend, queued, keep} {
		if errs := pool.AddLocals([]*transaction.Transaction{tx}); errs[0] != nil {
			t.Fatalf("admit: %v", errs[0])
		}
	}
	// First reset runs the one-off full sweep; nobody has code yet.
	r7Reset(pool, current, current)
	if !pool.Has(pend.Hash()) || !pool.Has(queued.Hash()) {
		t.Fatal("setup: txs missing after the first reset")
	}

	// A block carrying a SetCode tx with authority S arrives; S gets code.
	st.codes[from] = r7Designator
	next := &txpoolBlockStub{
		header:     &txpoolHeaderStub{number: uint256.NewInt(2), hash: types.HexToHash("0x2")},
		body:       &txpoolBodyStub{txs: []*transaction.Transaction{setCodeTxWithKey(t, key, 0)}},
		parentHash: current.header.Hash(),
		gasLimit:   30_000_000,
	}
	r7Reset(pool, current, next)
	if pool.Has(pend.Hash()) || pool.Has(queued.Hash()) || pool.GetTx(pend.Hash()) != nil || pool.GetTx(queued.Hash()) != nil {
		t.Fatal("S's transactions still in the pool after the delegation block")
	}
	pool.mu.RLock()
	_, p := pool.pending[from]
	_, q := pool.queue[from]
	pool.mu.RUnlock()
	if p || q {
		t.Fatalf("S still has a pending (%v) or queued (%v) list", p, q)
	}
	if !pool.Has(keep.Hash()) {
		t.Fatal("an unrelated sender's transaction was evicted")
	}
}

// A pooled transaction whose sender already has code (journal reload, or code
// that appeared with no SetCode tx we saw) goes on the first reset.
func TestReset_Profile1StartupSweepEvictsSenderWithCode(t *testing.T) {
	pool, current, st, _ := r7Pool(t)
	p1, _ := r7Configs()
	key, from := generateTestKey()
	st.balances[from] = new(uint256.Int).Lsh(uint256.NewInt(1), 100)
	tx := r7Signed(t, p1, key, 0, true)
	if errs := pool.AddLocals([]*transaction.Transaction{tx}); errs[0] != nil {
		t.Fatalf("admit: %v", errs[0])
	}
	st.codes[from] = r7Designator // appears behind the pool's back
	pool.mu.Lock()
	pool.codeSwept = false // the pool's own start-up reset may already have swept
	pool.mu.Unlock()
	r7Reset(pool, current, current)
	r7Gone(t, pool, tx.Hash())
}

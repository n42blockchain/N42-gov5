// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"math/big"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

// Pending transactions the P1 builder may refuse for a block -- a gas limit
// that fits the block alone but not after its sender's earlier pending one
// (200M then 300M), or any transaction of a sender the deferred vote check
// refuses (a sender with code) -- are not dropped by the pool's reset path:
// demoteUnexecutables drops only low nonces, per-transaction cost above the
// balance and gas above the block limit, and the Lifetime eviction touches
// queued transactions only. They stay pending until replaced or included.
func TestPendingBuilderRefusedTransactionsStay(t *testing.T) {
	pool, mock := newAuthTestPool()
	pool.priced = newTxPricedList(pool.all)
	pool.locals = newAccountSet()
	pool.currentMaxGas = 480_000_000
	pool.config.Lifetime = time.Nanosecond
	pool.beats = map[types.Address]time.Time{}
	signer := transaction.LatestSignerForChainID(big.NewInt(1))
	to := types.Address{0xbb}
	add := func(gases ...uint64) types.Address {
		key, _ := crypto.GenerateKey()
		addr := crypto.PubkeyToAddress(key.PublicKey)
		mock.balances[addr] = new(uint256.Int).Lsh(uint256.NewInt(1), 100)
		list := newTxsList(true)
		for nonce, gas := range gases {
			tx, err := transaction.SignTx(transaction.NewTransaction(uint64(nonce), addr, &to, uint256.NewInt(0), gas, uint256.NewInt(1), nil), signer, key)
			if err != nil {
				t.Fatal(err)
			}
			list.Add(tx, 10)
			pool.all.Add(tx, false)
		}
		pool.pending[addr] = list
		pool.beats[addr] = time.Now().Add(-time.Hour)
		return addr
	}
	stacked := add(200_000_000, 300_000_000)
	single := add(21_000) // e.g. a delegated sender's one in-flight tx
	pool.demoteUnexecutables()
	pool.evictStaleQueued()
	if l := pool.pending[stacked]; l == nil || l.Len() != 2 {
		t.Fatalf("200M+300M sender: pending %v, want both", l)
	}
	if l := pool.pending[single]; l == nil || l.Len() != 1 {
		t.Fatalf("single sender: pending %v, want its transaction", l)
	}
}

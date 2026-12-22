// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"math/big"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	event "github.com/n42blockchain/N42/modules/event/v2"
)

// A NewLocalTxsEvent subscriber that does not read (the tx gossip
// broadcaster stuck in a publish) must not hold local submissions: AddLocal
// returns at once and the transaction is in the pool.
func TestAddLocalNotBlockedByStuckLocalTxsSubscriber(t *testing.T) {
	_, outside := profile1PoolConfigs()
	key, sender := generateTestKey()
	pool := p1SelfSponsoredPool(outside, sender)
	stubScheduler(t, pool)

	unbuffered := make(chan common.NewLocalTxsEvent)
	full := make(chan common.NewLocalTxsEvent, 1)
	full <- common.NewLocalTxsEvent{}
	for _, ch := range []chan common.NewLocalTxsEvent{unbuffered, full} {
		sub, err := event.GlobalEvent.Subscribe(ch)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Unsubscribe)
	}

	to := types.HexToAddress("0x00000000000000000000000000000000000000aa")
	for nonce := uint64(0); nonce < 4; nonce++ {
		tx, err := transaction.SignNewTx(key, transaction.LatestSignerForChainID(big.NewInt(1)), &transaction.DynamicFeeTx{
			ChainID:   uint256.NewInt(1),
			Nonce:     nonce,
			GasTipCap: uint256.NewInt(1),
			GasFeeCap: uint256.NewInt(10),
			Gas:       21_000,
			To:        &to,
			Value:     uint256.NewInt(0),
		})
		if err != nil {
			t.Fatal(err)
		}
		tx.SetFrom(sender)
		done := make(chan error, 1)
		go func() { done <- pool.AddLocal(tx) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("AddLocal nonce %d: %v", nonce, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("AddLocal nonce %d blocked behind a stuck NewLocalTxsEvent subscriber", nonce)
		}
		if !pool.Has(tx.Hash()) {
			t.Fatalf("nonce %d not in the pool", nonce)
		}
	}
	select {
	case ev := <-full:
		if len(ev.Txs) != 1 || ev.Txs[0].Nonce() != 3 {
			t.Fatalf("full subscriber holds %d txs, want the newest announcement (nonce 3)", len(ev.Txs))
		}
	default:
		t.Fatal("full subscriber holds no announcement")
	}
}

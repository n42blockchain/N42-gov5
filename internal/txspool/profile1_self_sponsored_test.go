// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/params"
)

// p1SetCodeTx signs a type-4 tx from senderKey carrying one authorization per
// authKeys entry (each signed by that key). A nil key yields an authorization
// whose signature cannot be recovered.
func p1SetCodeTx(t *testing.T, senderKey *ecdsa.PrivateKey, nonce uint64, authKeys ...*ecdsa.PrivateKey) *transaction.Transaction {
	t.Helper()
	var list transaction.AuthorizationList
	for _, k := range authKeys {
		auth := &transaction.Authorization{
			ChainID: *uint256.NewInt(1),
			Address: types.HexToAddress("0x00000000000000000000000000000000000000ff"),
		}
		if k == nil {
			auth.R, auth.S, auth.V = uint256.NewInt(0), uint256.NewInt(0), uint256.NewInt(7)
		} else {
			sh := auth.SigningHash()
			sig, err := crypto.Sign(sh[:], k)
			if err != nil {
				t.Fatal(err)
			}
			auth.R = uint256.NewInt(0).SetBytes(sig[:32])
			auth.S = uint256.NewInt(0).SetBytes(sig[32:64])
			auth.V = uint256.NewInt(uint64(sig[64]))
		}
		list = append(list, auth)
	}
	to := types.HexToAddress("0x00000000000000000000000000000000000000aa")
	tx, err := transaction.SignNewTx(senderKey, transaction.LatestSignerForChainID(big.NewInt(1)), &transaction.SetCodeTx{
		ChainID:   uint256.NewInt(1),
		Nonce:     nonce,
		GasTipCap: uint256.NewInt(1),
		GasFeeCap: uint256.NewInt(10),
		Gas:       200_000,
		To:        &to,
		Value:     uint256.NewInt(0),
		AuthList:  list,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func p1SelfSponsoredPool(cfg *params.ChainConfig, funded ...types.Address) *TxsPool {
	pool := g49NewValidationPool()
	pool.config = TxsPoolConfig{GlobalSlots: 1024, GlobalQueue: 1024, AccountSlots: 16, AccountQueue: 64}
	c := *cfg
	c.PragueTime = big.NewInt(0)
	pool.chainconfig = &c
	pool.all = newTxLookup()
	pool.pending = make(map[types.Address]*txsList)
	pool.queue = make(map[types.Address]*txsList)
	pool.beats = make(map[types.Address]time.Time)
	pool.locals = newAccountSet()
	pool.priced = newTxPricedList(pool.all)
	pool.pendingNonces = newTxNoncer(pool.currentState)
	pool.ctx = context.Background()
	for _, a := range funded {
		pool.currentState.(*mockReadState).balances[a] = new(uint256.Int).Lsh(uint256.NewInt(1), 100)
	}
	return pool
}

// stubScheduler answers requestPromoteExecutables the way scheduleLoop does.
func stubScheduler(t *testing.T, pool *TxsPool) {
	t.Helper()
	pool.reqPromoteCh = make(chan *accountSet)
	pool.reorgDoneCh = make(chan chan struct{})
	pool.schedulerLive.Store(true)
	ctx, cancel := context.WithCancel(pool.ctx)
	pool.ctx = ctx
	t.Cleanup(cancel)
	go func() {
		for {
			select {
			case <-pool.reqPromoteCh:
				done := make(chan struct{})
				close(done)
				select {
				case pool.reorgDoneCh <- done:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

// On Profile 1 the vote check refuses a block holding a type-4 whose authority
// is its own sender (authority_is_sender), so the pool refuses it at admission
// on the local and the gossip paths. A sponsored one is admitted; off Profile 1
// the rule does not apply.
func TestProfile1RefusesSelfSponsoredSetCode(t *testing.T) {
	profile1, outside := profile1PoolConfigs()
	skey, sender := generateTestKey()
	akey, _ := generateTestKey()

	self := p1SetCodeTx(t, skey, 0, skey)
	mixed := p1SetCodeTx(t, skey, 0, akey, skey)
	sponsored := p1SetCodeTx(t, skey, 0, akey)
	unrecoverable := p1SetCodeTx(t, skey, 0, akey, nil)
	for _, tx := range []*transaction.Transaction{self, mixed, sponsored, unrecoverable} {
		tx.SetFrom(sender)
	}

	t.Run("validateTx", func(t *testing.T) {
		pool := p1SelfSponsoredPool(profile1, sender)
		for name, tx := range map[string]*transaction.Transaction{"self": self, "self among others": mixed} {
			if err := pool.validateTx(tx, true, nil); !errors.Is(err, ErrSelfSponsoredSetCode) {
				t.Fatalf("%s: err = %v, want ErrSelfSponsoredSetCode", name, err)
			}
		}
		for name, tx := range map[string]*transaction.Transaction{"sponsored": sponsored, "unrecoverable authority ignored": unrecoverable} {
			if err := pool.validateTx(tx, true, nil); err != nil {
				t.Fatalf("%s: err = %v, want admitted", name, err)
			}
		}
		pool = p1SelfSponsoredPool(outside, sender)
		if err := pool.validateTx(self, true, nil); err != nil {
			t.Fatalf("outside Profile 1: err = %v, want admitted", err)
		}
	})

	if ErrSelfSponsoredSetCode.Error() != "self-sponsored authorization is not includable on Profile 1" {
		t.Fatalf("error text = %q", ErrSelfSponsoredSetCode.Error())
	}

	t.Run("AddLocal", func(t *testing.T) {
		pool := p1SelfSponsoredPool(profile1, sender)
		stubScheduler(t, pool)
		if err := pool.AddLocal(self); !errors.Is(err, ErrSelfSponsoredSetCode) {
			t.Fatalf("AddLocal: err = %v", err)
		}
		if pool.Has(self.Hash()) {
			t.Fatal("refused tx is in the pool")
		}
	})
	t.Run("AddRemotes sponsored", func(t *testing.T) {
		pool := p1SelfSponsoredPool(profile1, sender)
		stubScheduler(t, pool)
		if errs := pool.AddRemotes([]*transaction.Transaction{sponsored}); errs[0] != nil {
			t.Fatalf("sponsored: err = %v", errs[0])
		}
		if !pool.Has(sponsored.Hash()) {
			t.Fatal("sponsored tx not admitted")
		}
	})
	t.Run("AddRemotes", func(t *testing.T) {
		pool := p1SelfSponsoredPool(profile1, sender)
		stubScheduler(t, pool)
		errs := pool.AddRemotes([]*transaction.Transaction{self})
		if !errors.Is(errs[0], ErrSelfSponsoredSetCode) {
			t.Fatalf("AddRemotes: err = %v", errs[0])
		}
		if pool.Has(self.Hash()) {
			t.Fatal("refused tx is in the pool")
		}
	})
}

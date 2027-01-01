// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/params"
)

// The pool refuses a set-code transaction with a bad signature or a foreign
// chain id although its authorization list is fine.
func TestValidateSenderSetCodeSignature(t *testing.T) {
	pool := &TxsPool{chainconfig: &params.ChainConfig{ChainID: big.NewInt(1)}}
	key := mustKey(t)
	good, err := transaction.SignTx(setCodeTxWithKey(t, key, 0), transaction.LatestSignerForChainID(big.NewInt(1)), key)
	if err != nil {
		t.Fatal(err)
	}
	v, r, s := good.RawSignatureValues()
	n := uint256.MustFromBig(crypto.S256().Params().N)
	one, zero := uint256.NewInt(1), new(uint256.Int)
	for _, tc := range []struct {
		name           string
		chain, v, r, s *uint256.Int
		want           bool
	}{
		{"good", one, v, r, s, true},
		{"r zero", one, v, zero, s, false},
		{"r is N", one, v, n, s, false},
		{"r not on the curve", one, v, uint256.NewInt(5), s, false},
		{"s zero", one, v, r, zero, false},
		{"s is N", one, v, r, n, false},
		{"high s", one, new(uint256.Int).Xor(v, one), r, new(uint256.Int).Sub(n, s), false},
		{"parity 2", one, uint256.NewInt(2), r, s, false},
		{"parity 27", one, uint256.NewInt(27), r, s, false},
		{"parity 256", one, new(uint256.Int).Add(v, uint256.NewInt(256)), r, s, false},
		{"parity 2^64", one, new(uint256.Int).Add(v, new(uint256.Int).Lsh(one, 64)), r, s, false},
		{"chain id", uint256.NewInt(2), v, r, s, false},
	} {
		tx := transaction.NewTx(&transaction.SetCodeTx{
			ChainID: tc.chain, Nonce: good.Nonce(), GasTipCap: good.GasTipCap(), GasFeeCap: good.GasFeeCap(), Gas: good.Gas(),
			To: good.To(), Value: good.Value(), Data: good.Data(), AuthList: good.AuthList(), V: tc.v, R: tc.r, S: tc.s,
		})
		if len(tx.AuthList()) == 0 {
			t.Fatal("the authorization list is empty")
		}
		if got := pool.validateSender(tx); got != tc.want {
			t.Errorf("%s: accepted = %v, want %v", tc.name, got, tc.want)
		}
	}
}

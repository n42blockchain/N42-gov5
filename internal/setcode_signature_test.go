// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

// A block with a set-code transaction whose signature or chain id is bad is
// refused although the authorization list is fine: by the execution when the
// transaction names no sender, by the sender check when it names the signer.
func TestBlockSetCodeSignature(t *testing.T) {
	senderKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	from := crypto.PubkeyToAddress(senderKey.PublicKey)
	to := types.Address{0x22}
	auth := signAuthorization(t, senderKey, &transaction.Authorization{ChainID: *uint256.NewInt(1), Address: to, Nonce: 1})
	build := func(chain, v, r, s *uint256.Int) *transaction.SetCodeTx {
		return &transaction.SetCodeTx{
			ChainID: chain, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(100), Gas: 100_000,
			To: &to, Value: new(uint256.Int), AuthList: transaction.AuthorizationList{auth}, V: v, R: r, S: s,
		}
	}
	signer := transaction.LatestSignerForChainID(big.NewInt(1))
	one, zero := uint256.NewInt(1), new(uint256.Int)
	signed, err := transaction.SignNewTx(senderKey, signer, build(one, nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	v, r, s := signed.RawSignatureValues()
	n := uint256.MustFromBig(crypto.S256().Params().N)
	anyErr := errors.New("any")
	for _, tc := range []struct {
		name           string
		chain, v, r, s *uint256.Int
		want           error
	}{
		{"good", one, v, r, s, nil},
		{"r zero", one, v, zero, s, transaction.ErrInvalidSig},
		{"r is N", one, v, n, s, transaction.ErrInvalidSig},
		{"r not on the curve", one, v, uint256.NewInt(5), s, anyErr},
		{"s zero", one, v, r, zero, transaction.ErrInvalidSig},
		{"s is N", one, v, r, n, transaction.ErrInvalidSig},
		{"high s", one, new(uint256.Int).Xor(v, one), r, new(uint256.Int).Sub(n, s), transaction.ErrInvalidSig},
		{"parity 2", one, uint256.NewInt(2), r, s, transaction.ErrInvalidSig},
		{"parity 27", one, uint256.NewInt(27), r, s, transaction.ErrInvalidSig},
		{"parity 256", one, new(uint256.Int).Add(v, uint256.NewInt(256)), r, s, transaction.ErrInvalidSig},
		{"parity 2^64", one, new(uint256.Int).Add(v, new(uint256.Int).Lsh(one, 64)), r, s, transaction.ErrInvalidSig},
		{"chain id", uint256.NewInt(2), v, r, s, transaction.ErrInvalidChainId},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := func() transaction.TxData { return build(tc.chain, tc.v, tc.r, tc.s) }
			// No account is funded, so a transaction that passes the signature ends there.
			err := applyShapeTestTx(t, testStateTransitionChainConfig(), inner, func(tx *transaction.Transaction) *transaction.Transaction { return tx })
			named := transaction.NewTx(inner())
			named.SetFrom(from)
			verr := verifyBlockSenders(signer, []*transaction.Transaction{named})
			switch tc.want {
			case nil:
				if !errors.Is(err, ErrInsufficientFunds) || verr != nil {
					t.Fatalf("execution: %v, sender check: %v", err, verr)
				}
			case anyErr:
				if err == nil || errors.Is(err, ErrInsufficientFunds) || verr == nil {
					t.Fatalf("execution: %v, sender check: %v", err, verr)
				}
			default:
				if !errors.Is(err, tc.want) || verr == nil {
					t.Fatalf("execution: %v, want %v, sender check: %v", err, tc.want, verr)
				}
			}
		})
	}
}

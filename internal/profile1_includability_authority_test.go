// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
)

// Question 2: an authorization bumps its AUTHORITY's nonce at execution
// (state_transition_amsterdam.go:358); checkSenderStates expects nonces
// contiguous from the parent state counting only the sender's own
// transactions (deferred_includable.go:364-373) and never reads the
// authorization lists. Cases:
//   - B's set-code tx carries A's authorization (nonce n), then A's tx with
//     nonce n: PASSES the check, FAILS import (nonce too low).
//   - self-sponsored: A's set-code tx (nonce n) carries A's authorization
//     (nonce n+1), then A's tx n+1: PASSES, FAILS (state is n+2).
//   - A's tx n first, then B's authorization for A with nonce n+1: both pass.
//   - B's authorization for A (nonce n), then A's tx n+1: the check REFUSES,
//     execution succeeds (liveness only).
//   - an authorization with a wrong nonce is skipped at execution
//     (state_transition_amsterdam.go:328-330): both pass.
func TestP1AuthorizationBumpsSenderNonce(t *testing.T) {
	bKey, bAddr := v3Key(t)
	aKey, aAddr := isoundKey(t, "isound-authority-A")
	alloc := map[types.Address]conf.GenesisAccount{
		bAddr: {Balance: v3SenderBalanceWei},
		aAddr: {Balance: v3SenderBalanceWei},
	}
	delegate := types.Address{0xcc}
	const setCodeGas = 1_000_000

	t.Run("authorization then authority tx: passes, fails import", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundSetCode(t, r, bKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 0, delegate)),
			isoundDynamic(t, r, aKey, 0, bAddr, uint256.NewInt(1), 21_000, nil),
		}
		passesButFails(t, r, txs, 1, ErrNonceTooLow)
	})
	t.Run("self-sponsored authorization: passes, fails import", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundSetCode(t, r, aKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 1, delegate)),
			isoundDynamic(t, r, aKey, 1, bAddr, uint256.NewInt(1), 21_000, nil),
		}
		passesButFails(t, r, txs, 1, ErrNonceTooLow)
	})
	t.Run("authority tx then authorization: both pass", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundDynamic(t, r, aKey, 0, bAddr, uint256.NewInt(1), 21_000, nil),
			isoundSetCode(t, r, bKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 1, delegate)),
		}
		hdr := isoundHeader(r)
		if err := isoundCheck(r, hdr, txs); err != nil {
			t.Fatalf("check: %v", err)
		}
		if _, idx, err, ibs := isoundImport(r, hdr, txs); idx != -1 {
			t.Fatalf("import failed at %d: %v", idx, err)
		} else if n := ibs.GetNonce(aAddr); n != 2 {
			t.Fatalf("A nonce %d, want 2", n)
		}
	})
	t.Run("authorization then authority tx at n+1: check refuses, import succeeds", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundSetCode(t, r, bKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 0, delegate)),
			isoundDynamic(t, r, aKey, 1, bAddr, uint256.NewInt(1), 21_000, nil),
		}
		hdr := isoundHeader(r)
		err := isoundCheck(r, hdr, txs)
		t.Logf("check: %v", err)
		if err == nil {
			t.Fatal("check passed, want the nonce refusal")
		}
		if _, idx, err, _ := isoundImport(r, hdr, txs); idx != -1 {
			t.Fatalf("import failed at %d: %v", idx, err)
		}
	})
	t.Run("wrong-nonce authorization is skipped: both pass", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundSetCode(t, r, bKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 5, delegate)),
			isoundDynamic(t, r, aKey, 0, bAddr, uint256.NewInt(1), 21_000, nil),
		}
		hdr := isoundHeader(r)
		if err := isoundCheck(r, hdr, txs); err != nil {
			t.Fatalf("check: %v", err)
		}
		if _, idx, err, ibs := isoundImport(r, hdr, txs); idx != -1 {
			t.Fatalf("import failed at %d: %v", idx, err)
		} else if code := ibs.GetCode(aAddr); len(code) != 0 {
			t.Fatalf("A has code %x, want none (authorization skipped)", code)
		}
	})
	t.Run("authorization the gas cannot cover is reverted: both pass", func(t *testing.T) {
		// Whether the authority's nonce moves depends on the set-code tx's gas
		// at execution: a halted authorization list is reverted whole
		// (state_transition_amsterdam.go:241-244).
		r, _ := newV3Runner(t, alloc)
		auth := isoundAuth(t, r, aKey, 0, delegate)
		ig, _ := IntrinsicGas(nil, nil, transaction.AuthorizationList{auth}, false, true, true, true, true, true, false, false)
		txs := []*transaction.Transaction{
			isoundSetCode(t, r, bKey, 0, bAddr, uint256.NewInt(0), ig, auth),
			isoundDynamic(t, r, aKey, 0, bAddr, uint256.NewInt(1), 21_000, nil),
		}
		hdr := isoundHeader(r)
		if err := isoundCheck(r, hdr, txs); err != nil {
			t.Fatalf("check: %v", err)
		}
		if _, idx, err, _ := isoundImport(r, hdr, txs); idx != -1 {
			t.Fatalf("import failed at %d: %v", idx, err)
		}
	})
}

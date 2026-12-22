// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
)

// An authorization bumps its AUTHORITY's nonce at execution
// (state_transition_amsterdam.go:358), which the per-sender check against
// the parent cannot model. The authority rule refuses any block where a
// recovered authority is also a sender, in either order, self-sponsored
// included. Cases:
//   - B's set-code tx carries A's authorization (nonce n), then A's tx with
//     nonce n: refused; import would fail (nonce too low).
//   - self-sponsored: A's set-code tx (nonce n) carries A's authorization
//     (nonce n+1), then A's tx n+1: refused; import would fail.
//   - A's tx n first, then B's authorization for A with nonce n+1: refused
//     (import succeeds: liveness cost of the rule).
//   - B's authorization for A (nonce n), then A's tx n+1: refused (import
//     succeeds).
//   - an authorization execution skips (wrong nonce, or one the gas cannot
//     cover): refused all the same (import succeeds); the rule is decided
//     without state.
func TestP1AuthorizationBumpsSenderNonce(t *testing.T) {
	bKey, bAddr := v3Key(t)
	aKey, aAddr := isoundKey(t, "isound-authority-A")
	alloc := map[types.Address]conf.GenesisAccount{
		bAddr: {Balance: v3SenderBalanceWei},
		aAddr: {Balance: v3SenderBalanceWei},
	}
	delegate := types.Address{0xcc}
	const setCodeGas = 1_000_000

	t.Run("authorization then authority tx: refused, import fails", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundSetCode(t, r, bKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 0, delegate)),
			isoundDynamic(t, r, aKey, 0, bAddr, uint256.NewInt(1), 21_000, nil),
		}
		refusedAndFails(t, r, txs, "is an authority of an earlier authorization", ErrProfile1AuthorityIsSender, 1, ErrNonceTooLow)
	})
	t.Run("self-sponsored authorization: refused, import fails", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundSetCode(t, r, aKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 1, delegate)),
			isoundDynamic(t, r, aKey, 1, bAddr, uint256.NewInt(1), 21_000, nil),
		}
		refusedAndFails(t, r, txs, "is a sender in the block", ErrProfile1AuthorityIsSender, 1, ErrNonceTooLow)
	})
	t.Run("authority tx then authorization: refused, import succeeds", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundDynamic(t, r, aKey, 0, bAddr, uint256.NewInt(1), 21_000, nil),
			isoundSetCode(t, r, bKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 1, delegate)),
		}
		hdr := isoundHeader(r)
		if err := isoundCheck(r, hdr, txs); err == nil || !errors.Is(err, ErrProfile1AuthorityIsSender) {
			t.Fatalf("check: %v, want the authority refusal", err)
		}
		if _, idx, err, ibs := isoundImport(r, hdr, txs); idx != -1 {
			t.Fatalf("import failed at %d: %v", idx, err)
		} else if n := ibs.GetNonce(aAddr); n != 2 {
			t.Fatalf("A nonce %d, want 2", n)
		}
	})
	t.Run("authorization then authority tx at n+1: refused, import succeeds", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundSetCode(t, r, bKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 0, delegate)),
			isoundDynamic(t, r, aKey, 1, bAddr, uint256.NewInt(1), 21_000, nil),
		}
		hdr := isoundHeader(r)
		err := isoundCheck(r, hdr, txs)
		t.Logf("check: %v", err)
		if err == nil || !errors.Is(err, ErrProfile1AuthorityIsSender) {
			t.Fatalf("check: %v, want the authority refusal", err)
		}
		if _, idx, err, _ := isoundImport(r, hdr, txs); idx != -1 {
			t.Fatalf("import failed at %d: %v", idx, err)
		}
	})
	t.Run("wrong-nonce authorization: refused, import succeeds", func(t *testing.T) {
		r, _ := newV3Runner(t, alloc)
		txs := []*transaction.Transaction{
			isoundSetCode(t, r, bKey, 0, bAddr, uint256.NewInt(0), setCodeGas, isoundAuth(t, r, aKey, 5, delegate)),
			isoundDynamic(t, r, aKey, 0, bAddr, uint256.NewInt(1), 21_000, nil),
		}
		hdr := isoundHeader(r)
		if err := isoundCheck(r, hdr, txs); err == nil || !errors.Is(err, ErrProfile1AuthorityIsSender) {
			t.Fatalf("check: %v, want the authority refusal", err)
		}
		if _, idx, err, ibs := isoundImport(r, hdr, txs); idx != -1 {
			t.Fatalf("import failed at %d: %v", idx, err)
		} else if code := ibs.GetCode(aAddr); len(code) != 0 {
			t.Fatalf("A has code %x, want none (authorization skipped)", code)
		}
	})
	t.Run("authorization the gas cannot cover: refused, import succeeds", func(t *testing.T) {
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
		if err := isoundCheck(r, hdr, txs); err == nil || !errors.Is(err, ErrProfile1AuthorityIsSender) {
			t.Fatalf("check: %v, want the authority refusal", err)
		}
		if _, idx, err, _ := isoundImport(r, hdr, txs); idx != -1 {
			t.Fatalf("import failed at %d: %v", idx, err)
		}
	})
}

// Every sender holding code is refused, an EIP-7702 delegation designator
// included: a delegated EOA's code can run when any transaction in the block
// calls it and move its balance or nonce, which the check against the
// parent cannot model. A plain EOA control passes.
func TestP1CodeBearingSenderIsRefused(t *testing.T) {
	dKey, dAddr := isoundKey(t, "isound-delegated-sender")
	cKey, cAddr := isoundKey(t, "isound-contract-sender")
	eKey, eAddr := isoundKey(t, "isound-plain-sender")
	designator := append([]byte{0xef, 0x01, 0x00}, make([]byte, 20)...)
	designator[3] = 0xcc
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{
		dAddr: {Balance: v3SenderBalanceWei, Code: designator},
		cAddr: {Balance: v3SenderBalanceWei, Code: []byte{0x00}},
		eAddr: {Balance: v3SenderBalanceWei},
	})
	to := types.Address{0x01, 0x02}
	for _, c := range []struct {
		name string
		tx   *transaction.Transaction
		ok   bool
	}{
		{"delegated EOA", isoundDynamic(t, r, dKey, 0, to, uint256.NewInt(1), 50_000, nil), false},
		{"contract", isoundDynamic(t, r, cKey, 0, to, uint256.NewInt(1), 50_000, nil), false},
		{"plain EOA", isoundDynamic(t, r, eKey, 0, to, uint256.NewInt(1), 50_000, nil), true},
	} {
		err := isoundCheck(r, isoundHeader(r), []*transaction.Transaction{c.tx})
		t.Logf("%s: %v", c.name, err)
		if c.ok != (err == nil) || (!c.ok && !strings.Contains(err.Error(), "has code")) {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
}

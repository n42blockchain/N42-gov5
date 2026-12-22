// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package parallel

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// Balance deltas are credits and saturate at 2^256-1 like the serial path.

func maxU256() *uint256.Int { return new(uint256.Int).SetAllOne() }

func encAccBal(nonce uint64, bal *uint256.Int) []byte {
	a := account.StateAccount{Initialised: true, Nonce: nonce, Balance: *bal}
	return a.MarshalV2()
}

func TestComposeAccountSaturates(t *testing.T) {
	near := new(uint256.Int).SubUint64(maxU256(), 1)
	got := decAcc(t, composeAccount(encAccBal(1, near), uint256.NewInt(5)))
	if !got.Balance.Eq(maxU256()) || got.Nonce != 1 {
		t.Fatalf("composed = balance %s nonce %d, want 2^256-1 / 1", got.Balance.Hex(), got.Nonce)
	}
	// A fresh account holding a delta-only credit.
	if got := decAcc(t, composeAccount(nil, maxU256())); !got.Balance.Eq(maxU256()) {
		t.Fatalf("fresh composed = %s", got.Balance.Hex())
	}
}

func TestMVS_DeltaSumSaturates(t *testing.T) {
	m := NewMVS()
	k := LocationKey{Field: FieldBalance}
	k.Address[0] = 0x5a
	m.Write(k, 0, 0, encAcc(1, 10))
	m.WriteDelta(k, 1, 0, maxU256())
	m.WriteDelta(k, 2, 0, uint256.NewInt(5))

	if _, _, _, found, d := m.ReadAccount(k, 3); !found || d == nil || !d.Eq(maxU256()) {
		t.Fatalf("ReadAccount delta = %v, want 2^256-1", d)
	}
	v, _, _, ok := m.Read(k, 3)
	if !ok {
		t.Fatal("Read: not found")
	}
	if a := decAcc(t, v); !a.Balance.Eq(maxU256()) {
		t.Fatalf("Read composed = %s, want 2^256-1", a.Balance.Hex())
	}
	var applied []byte
	_ = m.ApplyAll(3, func(key LocationKey, value []byte, delta *uint256.Int) error {
		if key == k {
			applied = value
		}
		return nil
	})
	if a := decAcc(t, applied); !a.Balance.Eq(maxU256()) {
		t.Fatalf("ApplyAll composed = %s, want 2^256-1", a.Balance.Hex())
	}

	// Delta-only key: the summed delta saturates.
	k2 := k
	k2.Address[0] = 0x5b
	m.WriteDelta(k2, 1, 0, maxU256())
	m.WriteDelta(k2, 2, 0, uint256.NewInt(7))
	_ = m.ApplyAll(3, func(key LocationKey, value []byte, delta *uint256.Int) error {
		if key == k2 && (delta == nil || !delta.Eq(maxU256())) {
			t.Fatalf("delta-only sum = %v, want 2^256-1", delta)
		}
		return nil
	})
}

// A credit that clamped cannot be a delta: new - original understates it,
// so composing onto another base would under-credit. It must be a full
// write, whose read is validated by value.
func TestStateWriterSaturatedCreditIsFullWrite(t *testing.T) {
	addr := types.Address{0x5a}
	near := new(uint256.Int).SubUint64(maxU256(), 1)
	orig := account.StateAccount{Initialised: true, Nonce: 1, Balance: *near}
	upd := orig
	upd.Balance = *maxU256()

	rw := NewReadWriteSet(0)
	w := NewParallelStateWriter(rw)
	w.SetDeltaEligible(func(types.Address) bool { return true })
	if err := w.UpdateAccountData(addr, &orig, &upd); err != nil {
		t.Fatal(err)
	}
	if len(rw.Writes) != 1 || rw.Writes[0].Delta != nil {
		t.Fatalf("saturated credit recorded as delta: %+v", rw.Writes)
	}

	// Below the ceiling the delta path is unchanged.
	rw2 := NewReadWriteSet(0)
	w.Rebind(rw2)
	low := account.StateAccount{Initialised: true, Nonce: 1, Balance: *uint256.NewInt(10)}
	lowUpd := low
	lowUpd.Balance = *uint256.NewInt(15)
	if err := w.UpdateAccountData(addr, &low, &lowUpd); err != nil {
		t.Fatal(err)
	}
	if len(rw2.Writes) != 1 || rw2.Writes[0].Delta == nil || rw2.Writes[0].Delta.Uint64() != 5 {
		t.Fatalf("plain credit not a delta: %+v", rw2.Writes)
	}
}

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package deposit

import (
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

type failingTx struct {
	kv.Tx
	err error
}

func (t failingTx) GetOne(string, []byte) ([]byte, error) { return nil, t.err }

// An address without a record, or with one in the form of versions before
// cea824c67, has no deposit; a failed read or a damaged record is an error.
func TestGetDepositInfoTellsAFailedReadFromNoDeposit(t *testing.T) {
	modules.N42Init()
	previousCfg := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = previousCfg })
	_, tx := memdb.NewTestTx(t)
	addr := types.Address{1}
	if info, err := GetDepositInfo(tx, addr); info != nil || err != nil {
		t.Errorf("no record: %v, %v", info, err)
	}
	sk, err := bls.RandKey()
	if err != nil {
		t.Fatal(err)
	}
	key := sk.PublicKey().Marshal()
	amount := new(uint256.Int).Mul(uint256.NewInt(50), uint256.NewInt(params.N))
	full := amount.Bytes32()
	record := func(key, amount []byte) []byte { return append(append([]byte{}, key...), amount...) }
	older := record(key, amount.Bytes())
	if len(older) != 57 {
		t.Fatalf("the older form of a 50 N deposit has %d bytes", len(older))
	}
	badKey := make([]byte, types.PublicKeyLength)
	for _, c := range []struct {
		name          string
		value         []byte
		deposit, fail bool
	}{
		{"empty", nil, false, false},
		{"current form", record(key, full[:]), true, false},
		{"older form", older, false, false},
		{"key only", key, false, false},
		{"shorter than a key", key[:types.PublicKeyLength-1], false, true},
		{"invalid key", record(badKey, full[:]), false, true},
		{"invalid key, older form", record(badKey, amount.Bytes()), false, true},
	} {
		if err := tx.Put(modules.Deposit, addr[:], c.value); err != nil {
			t.Fatal(err)
		}
		if info, err := GetDepositInfo(tx, addr); (info != nil) != c.deposit || (err != nil) != c.fail {
			t.Errorf("%s: %v, %v", c.name, info, err)
		}
	}
	disk := errors.New("input/output error")
	if info, err := GetDepositInfo(failingTx{tx, disk}, addr); info != nil || !errors.Is(err, disk) {
		t.Errorf("failed read: %v, %v", info, err)
	}
}

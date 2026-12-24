// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package deposit

import (
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

type failingTx struct {
	kv.Tx
	err error
}

func (t failingTx) GetOne(string, []byte) ([]byte, error) { return nil, t.err }

// An address without a usable record has no deposit; a failed read is an error.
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
	if err := tx.Put(modules.Deposit, addr[:], []byte("too-short")); err != nil {
		t.Fatal(err)
	}
	if info, err := GetDepositInfo(tx, addr); info != nil || err != nil {
		t.Errorf("unusable record: %v, %v", info, err)
	}
	disk := errors.New("input/output error")
	if info, err := GetDepositInfo(failingTx{tx, disk}, addr); info != nil || !errors.Is(err, disk) {
		t.Errorf("failed read: %v, %v", info, err)
	}
}

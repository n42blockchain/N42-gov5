// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// writeGenesisPlainAccount writes one alloc account and its storage the way
// the genesis writer does: Account keyed by addr(20), Storage keyed by the
// 52-byte addr||slot plain key.
func writeGenesisPlainAccount(t *testing.T, tx kv.RwTx, addr types.Address, balance uint64, slots map[types.Hash]uint64) {
	t.Helper()
	acct := account.NewAccount()
	acct.Initialised = true
	acct.Balance.SetUint64(balance)
	buf := make([]byte, acct.EncodingLengthForStorage())
	acct.EncodeForStorage(buf)
	if err := tx.Put(modules.Account, addr[:], buf); err != nil {
		t.Fatal(err)
	}
	for slot, v := range slots {
		val := uint256.NewInt(v)
		key := modules.PlainGenerateCompositeStorageKey(addr.Bytes(), slot.Bytes())
		if err := tx.Put(modules.Storage, key, val.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestQMDBGenesisKeepsAllocStorage pins that the genesis QMDB reader keeps
// alloc storage written under 52-byte plain keys. The reader used to accept
// only the old incarnation key lengths (54, >=60), so every genesis slot was
// dropped from the genesis root while the EVM still saw it.
func TestQMDBGenesisKeepsAllocStorage(t *testing.T) {
	db := memdb.NewTestDB(t)
	tx, err := db.BeginRw(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	addr := types.HexToAddress("0x000000000000000000000000000000000000c106")
	slots := map[types.Hash]uint64{
		types.BigToHash(uint256.NewInt(0x10).ToBig()): 1,
		types.BigToHash(uint256.NewInt(0x11).ToBig()): 5,
	}
	writeGenesisPlainAccount(t, tx, addr, 1, slots)

	accounts, storage, err := readPlainStateForQMDB(tx)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 {
		t.Fatalf("accounts: got %d want 1", len(accounts))
	}
	if got := len(storage[addr]); got != len(slots) {
		t.Fatalf("storage slots: got %d want %d", got, len(slots))
	}
	for slot, want := range slots {
		v := storage[addr][slot]
		if v == nil || v.Uint64() != want {
			t.Fatalf("slot %x: got %v want %d", slot, v, want)
		}
	}

	root, err := QMDBGenesisRoot(tx)
	if err != nil {
		t.Fatal(err)
	}
	noStorage, err := commitment.NewQMDBRootComputer().ComputeRoot(accounts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if root == noStorage {
		t.Fatal("genesis root ignores alloc storage")
	}
}

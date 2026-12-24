// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

var errUnreadDisk = errors.New("input/output error")

type unreadTx struct {
	kv.Tx
	table string
}

func (t unreadTx) GetOne(table string, k []byte) ([]byte, error) {
	if table == t.table {
		return nil, errUnreadDisk
	}
	return t.Tx.GetOne(table, k)
}

// checkUnread reads the block (hash, n), which has a body and no verifiers or
// rewards yet, in every state of those two records.
func checkUnread(t *testing.T, tx kv.RwTx, hash types.Hash, n uint64) {
	t.Helper()
	read := func(db kv.Getter) (*block.Body, error, error) {
		t.Helper()
		// The ordinary reader keeps giving the block in every state.
		blk := ReadBlock(db, hash, n)
		if blk == nil {
			t.Fatal("the block is not readable")
		}
		body := blk.Body().(*block.Body)
		verr, rerr := body.Unread()
		if block.UnreadVerifiers(body) != verr {
			t.Error("UnreadVerifiers and Unread differ")
		}
		return body, verr, rerr
	}
	if body, verr, rerr := read(tx); verr != nil || rerr != nil || len(body.Verifiers) != 0 || len(body.Rewards) != 0 {
		t.Errorf("absent records: %+v, %v, %v", body, verr, rerr)
	}
	if err := WriteVerifies(tx, hash, n, []*block.Verify{{Address: types.Address{7}}}); err != nil {
		t.Fatal(err)
	}
	if err := WriteRewards(tx, hash, n, []*block.Reward{{Address: types.Address{8}, Amount: uint256.NewInt(9)}}); err != nil {
		t.Fatal(err)
	}
	if body, verr, rerr := read(tx); verr != nil || rerr != nil || len(body.Verifiers) != 1 || len(body.Rewards) != 1 {
		t.Errorf("good records: %+v, %v, %v", body, verr, rerr)
	}
	if body, verr, rerr := read(unreadTx{tx, modules.BlockVerify}); !errors.Is(verr, errUnreadDisk) || rerr != nil || len(body.Rewards) != 1 {
		t.Errorf("failed read of the verifiers: %v, %v", verr, rerr)
	}
	if body, verr, rerr := read(unreadTx{tx, modules.BlockRewards}); verr != nil || !errors.Is(rerr, errUnreadDisk) || len(body.Verifiers) != 1 {
		t.Errorf("failed read of the rewards: %v, %v", verr, rerr)
	}
	for _, table := range []string{modules.BlockVerify, modules.BlockRewards} {
		if err := tx.Put(table, modules.BlockBodyKey(n, hash), make([]byte, 41)); err != nil {
			t.Fatal(err)
		}
	}
	if body, verr, rerr := read(tx); !errors.Is(verr, errRecordLength) || !errors.Is(rerr, errRecordLength) || len(body.Verifiers) != 0 || len(body.Rewards) != 0 {
		t.Errorf("records of another length: %+v, %v, %v", body, verr, rerr)
	}
}

func newUnreadTx(t *testing.T) kv.RwTx {
	t.Helper()
	modules.N42Init()
	previousCfg := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = previousCfg })
	_, tx := memdb.NewTestTx(t)
	return tx
}

func writeUnreadBlock(t *testing.T, tx kv.RwTx) types.Hash {
	t.Helper()
	blk := block.NewBlock(&block.Header{Number: uint256.NewInt(5), Difficulty: uint256.NewInt(1)}, nil).(*block.Block)
	if err := WriteBlock(tx, blk); err != nil {
		t.Fatal(err)
	}
	if err := WriteCanonicalHash(tx, blk.Hash(), 5); err != nil {
		t.Fatal(err)
	}
	return blk.Hash()
}

func TestBodyRecordsUnreadVerifiersAndRewards(t *testing.T) {
	tx := newUnreadTx(t)
	checkUnread(t, tx, writeUnreadBlock(t, tx), 5)
}

func TestSealedBodyRecordsUnreadVerifiersAndRewards(t *testing.T) {
	hashes, _ := buildFallbackFixture(t)
	tx := newUnreadTx(t)
	if err := WriteCanonicalHash(tx, hashes[5], 5); err != nil {
		t.Fatal(err)
	}
	checkUnread(t, tx, hashes[5], 5)
}

// A failed read stops the freeze, which is tried again later; a record of
// another length is frozen as before.
func TestCollectFreezeDataStopsOnAFailedRead(t *testing.T) {
	tx := newUnreadTx(t)
	hash := writeUnreadBlock(t, tx)
	for _, table := range []string{modules.BlockVerify, modules.BlockRewards} {
		if _, err := CollectFreezeData(unreadTx{tx, table}, 5, 1); !errors.Is(err, errUnreadDisk) {
			t.Errorf("failed read of %s: %v", table, err)
		}
		if err := tx.Put(table, modules.BlockBodyKey(5, hash), make([]byte, 41)); err != nil {
			t.Fatal(err)
		}
	}
	data, err := CollectFreezeData(tx, 5, 1)
	if err != nil || len(data.Bodies[0]) == 0 {
		t.Errorf("records of another length: %v", err)
	}
}

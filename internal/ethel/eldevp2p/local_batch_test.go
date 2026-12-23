// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build n42el

package eldevp2p

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/params"
)

type localExec struct {
	executionProvider
	db *lastTxDB
}

func (e localExec) RwDB() kv.RwDB { return e.db }

// lastTxDB remembers the write transaction it opened last: the open batch.
type lastTxDB struct {
	kv.RwDB
	tx kv.RwTx
	// left, when positive, counts the write transactions down to a failing one.
	left int
}

func (d *lastTxDB) BeginRw(ctx context.Context) (tx kv.RwTx, err error) {
	if d.left--; d.left == 0 {
		return nil, errors.New("disk")
	}
	d.tx, err = d.RwDB.BeginRw(ctx)
	return d.tx, err
}

// A block that fails after its first write leaves nothing in the database, and
// neither do the good blocks of its batch; earlier batches stay.
func TestFailedLocalBlockRollsItsBatchBack(t *testing.T) {
	const bad = commitInterval + 3
	for _, how := range []string{"error", "invalid", "none", "cancel", "commit", "reopen"} {
		db := &lastTxDB{RwDB: memdb.NewTestDB(t)}
		d := &Downloader{exec: localExec{db: db}, adapter: api.NewEngineStateAdapter(db, nil, &params.ChainConfig{}, nil)}
		if how == "reopen" {
			db.left = 2
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		row := func(n uint64) []byte { return binary.BigEndian.AppendUint64([]byte("row"), n) }
		head := d.executeLocal(ctx, 0, func(n uint64) (*block.Block, []*api.Withdrawal, types.Hash) {
			if n > bad {
				return nil, nil, types.Hash{}
			}
			return block.NewBlock(&block.Header{Number: uint256.NewInt(n), Difficulty: new(uint256.Int)}, nil).(*block.Block), nil, types.Hash{byte(n), 1}
		}, func(blk *block.Block, _ []*api.Withdrawal) (bool, types.Hash, error) {
			n := blk.Number64().Uint64()
			if err := db.tx.Put(progressTable, row(n), []byte{1}); err != nil {
				t.Fatal(err)
			}
			if n == bad && how == "cancel" {
				cancel()
			}
			if n == commitInterval && how == "commit" {
				db.tx.Rollback() // its commit fails
			}
			if n == bad && how == "error" {
				return false, types.Hash{}, errors.New("disk")
			}
			return n != bad || how != "invalid", types.Hash{}, nil
		})
		want := uint64(commitInterval)
		switch how {
		case "none":
			want = bad
		case "commit":
			want = 0
		}
		if head != want {
			t.Fatalf("%s: head %d, want %d", how, head, want)
		}
		if err := db.View(context.Background(), func(tx kv.Tx) error {
			for n := uint64(1); n <= bad; n++ {
				if v, err := tx.GetOne(progressTable, row(n)); err != nil || (len(v) > 0) != (n <= want) {
					t.Errorf("%s: row of block %d: %x %v", how, n, v, err)
				}
			}
			v, err := tx.GetOne(progressTable, progressKey)
			if err != nil || (want > 0) != (len(v) > 0) || want > 0 && binary.BigEndian.Uint64(v) != want {
				t.Errorf("%s: progress %x %v", how, v, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

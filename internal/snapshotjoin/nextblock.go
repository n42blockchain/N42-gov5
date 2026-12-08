// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"context"
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// DecodeNextBlock decodes next-block.rlp and binds it to next, the header
// of next-header.rlp (CP1 next-block amendment):
//
//	(a) the block's hash is next's hash;
//	(b) the transactions root of the body is next.TxHash;
//	(c) next.UncleHash is the empty-list hash (a block carries no ommers);
//	(d) with next.WithdrawalsHash set, the rewards root of the body equals
//	    it; without it, the body carries no rewards.
//
// Any failure is an error; the caller refuses the whole bundle.
func DecodeNextBlock(data []byte, next *block.Header) (*block.Block, error) {
	blk := new(block.Block)
	if err := rlp.DecodeBytes(data, blk); err != nil {
		return nil, fmt.Errorf("%s: %w", FileNextBlock, err)
	}
	if err := CheckNextBlock(blk, next); err != nil {
		return nil, err
	}
	return blk, nil
}

// CheckNextBlock runs checks (a)-(d) of DecodeNextBlock on a decoded block.
func CheckNextBlock(blk *block.Block, next *block.Header) error {
	if next == nil {
		return fmt.Errorf("%s: no next header to check it against", FileNextBlock)
	}
	if blk.Hash() != next.Hash() {
		return fmt.Errorf("%s is block %x, %s is %x", FileNextBlock, blk.Hash(), FileNextHeader, next.Hash())
	}
	if got := hash.DeriveShaErigon(transaction.EthTransactions(blk.Transactions())); got != next.TxHash {
		return fmt.Errorf("%s: transactions root %x, header %x", FileNextBlock, got, next.TxHash)
	}
	if next.UncleHash != hash.EmptyUncleHash {
		return fmt.Errorf("%s: header ommers hash %x is not the empty-list hash", FileNextBlock, next.UncleHash)
	}
	body, ok := blk.Body().(*block.Body)
	if !ok || body == nil {
		return fmt.Errorf("%s: block without a body", FileNextBlock)
	}
	if next.WithdrawalsHash != nil {
		if got := hash.DeriveSha(block.Rewards(body.Rewards)); got != *next.WithdrawalsHash {
			return fmt.Errorf("%s: rewards root %x, header withdrawalsRoot %x", FileNextBlock, got, *next.WithdrawalsHash)
		}
	} else if len(body.Rewards) != 0 {
		return fmt.Errorf("%s: the header has no withdrawalsRoot but the body carries %d rewards", FileNextBlock, len(body.Rewards))
	}
	return nil
}

// AuthorizedInserter is the part of the block chain InsertStoredNextBlock
// drives.
type AuthorizedInserter interface {
	InsertChainAuthorized([]block.IBlock) (int, error)
}

// StoredNextBlock returns block P+1 when db is a snapshot-installed node
// that has not executed it yet: the QMDB applied marker is exactly (P, the
// canonical hash of P) and block P+1 of the pivot marker is stored with a
// body. It returns nil otherwise (a genesis-synced node, P+1 already
// applied, or no stored body).
func StoredNextBlock(tx kv.Getter) (*block.Block, error) {
	bounds, ok, err := rawdb.ReadSnapshotBounds(tx)
	if err != nil || !ok || !bounds.IsSnapshot() {
		return nil, err
	}
	n, h, ok, err := rawdb.ReadQMDBApplied(tx)
	if err != nil || !ok || n != bounds.StateFrom {
		return nil, err
	}
	canon, err := rawdb.ReadCanonicalHash(tx, bounds.StateFrom)
	if err != nil {
		return nil, err
	}
	if canon == (types.Hash{}) || types.Hash(h) != canon {
		return nil, nil
	}
	if !rawdb.HasHeader(tx, bounds.NumberHash, bounds.Number) || !rawdb.HasBlock(tx, bounds.NumberHash, bounds.Number) {
		return nil, nil
	}
	blk := rawdb.ReadBlock(tx, bounds.NumberHash, bounds.Number)
	if blk == nil || blk.Hash() != bounds.NumberHash || blk.ParentHash() != canon {
		return nil, nil
	}
	return blk, nil
}

// InsertStoredNextBlock executes the block P+1 a bundle import stored, at
// node start before sync and consensus run, so no peer has to hold it. The
// bundle's anchor QC certified P+1, so the insert is authorized. It does
// nothing when StoredNextBlock finds no such block (idempotent: once P+1 is
// applied, the applied marker is above P). A failure is logged and
// returned; the node keeps running and takes P+1 from a peer.
func InsertStoredNextBlock(ctx context.Context, bc AuthorizedInserter, db kv.RoDB, logger log.Logger) (bool, error) {
	if logger == nil {
		logger = log.New()
	}
	var blk *block.Block
	if err := db.View(ctx, func(tx kv.Tx) error {
		var err error
		blk, err = StoredNextBlock(tx)
		return err
	}); err != nil {
		logger.Error("snapshot bundle: reading the stored next block failed; it will come from a peer", "err", err)
		return false, err
	}
	if blk == nil {
		return false, nil
	}
	number := blk.Number64().Uint64()
	if _, err := bc.InsertChainAuthorized([]block.IBlock{blk}); err != nil {
		logger.Error("snapshot bundle: executing the stored next block failed; it will come from a peer", "number", number, "hash", blk.Hash(), "err", err)
		return false, err
	}
	// A nil insert error is not evidence of execution (a future-queued
	// block returns nil too): check the applied marker.
	var applied bool
	if err := db.View(ctx, func(tx kv.Tx) error {
		n, h, ok, err := rawdb.ReadQMDBApplied(tx)
		applied = err == nil && ok && n == number && types.Hash(h) == blk.Hash()
		return err
	}); err != nil || !applied {
		err = fmt.Errorf("block %d %x is not the applied head after the insert (%v)", number, blk.Hash(), err)
		logger.Error("snapshot bundle: the stored next block did not execute; it will come from a peer", "number", number, "hash", blk.Hash(), "err", err)
		return false, err
	}
	logger.Info("snapshot bundle: executed the stored next block", "number", number, "hash", blk.Hash(), "txs", len(blk.Transactions()))
	return true, nil
}

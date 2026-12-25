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
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// DecodeNextBlock decodes next-block.rlp and binds it to next, the header
// of next-header.rlp (CP1 next-block amendment, draft 3):
//
//	(a) the block's hash is next's hash;
//	(b) the transactions root of the body, by the consensus rule
//	    (nextTxRoot: block.TxRootAt's profile-1 rule), is next.TxHash;
//	(c) the body carries no ommers (a gov5 block has none by construction)
//	    and, on profile 1, next.UncleHash is the B3 value, zero;
//	(d) with next.WithdrawalsHash set, the rewards root of the body equals
//	    it; without it, the body carries no rewards;
//	(e) on profile 1, the body content no root binds: no verifiers and no
//	    fifth (ZkProof) slot.
//
// Any failure is an error; the caller refuses the whole bundle.
func DecodeNextBlock(cfg *params.ChainConfig, data []byte, next *block.Header) (*block.Block, error) {
	blk := new(block.Block)
	if err := rlp.DecodeBytes(data, blk); err != nil {
		return nil, fmt.Errorf("%s: %w", FileNextBlock, err)
	}
	if err := CheckNextBlock(cfg, blk, next); err != nil {
		return nil, err
	}
	return blk, nil
}

// CheckNextBlock runs checks (a)-(e) of DecodeNextBlock on a decoded block.
func CheckNextBlock(cfg *params.ChainConfig, blk *block.Block, next *block.Header) error {
	return checkBlock(cfg, blk, next, FileNextBlock, FileNextHeader)
}

// checkBlock runs the checks of DecodeNextBlock on the block of file and the
// header of headerFile.
func checkBlock(cfg *params.ChainConfig, blk *block.Block, next *block.Header, file, headerFile string) error {
	if next == nil {
		return fmt.Errorf("%s: no header to check it against", file)
	}
	profile1 := cfg != nil && cfg.IsProfile1()
	// (a)
	if blk.Hash() != next.Hash() {
		return fmt.Errorf("%s is block %x, %s is %x", file, blk.Hash(), headerFile, next.Hash())
	}
	// (b)
	if got := nextTxRoot(cfg, blk); got != next.TxHash {
		return fmt.Errorf("%s: transactions root %x, header %x", file, got, next.TxHash)
	}
	// (c) Mirrors the ommers-hash case of hotstuff's checkProfile1Constants
	// (B3, header_profile.go). The anchor already binds the header; the
	// check keeps the bundle reader independent of that.
	if profile1 && next.UncleHash != (types.Hash{}) {
		return fmt.Errorf("%s: %w: %s", file, hotstuff.ErrProfile1OmmersHash, next.UncleHash.Hex())
	}
	body, ok := blk.Body().(*block.Body)
	if !ok || body == nil {
		return fmt.Errorf("%s: block without a body", file)
	}
	// (d)
	if next.WithdrawalsHash != nil {
		if got := hash.DeriveSha(block.Rewards(body.Rewards)); got != *next.WithdrawalsHash {
			return fmt.Errorf("%s: rewards root %x, header withdrawalsRoot %x", file, got, *next.WithdrawalsHash)
		}
	} else if len(body.Rewards) != 0 {
		return fmt.Errorf("%s: the header has no withdrawalsRoot but the body carries %d rewards", file, len(body.Rewards))
	}
	// (e) The same two conditions as checkProfile1BodyVerifiers and
	// checkProfile1BodyZkProof (internal/profile1_tx.go), mirrored here:
	// package internal's tests import this package, so it cannot import
	// package internal back. The fifth slot must be absent, not only empty.
	if profile1 {
		if n := len(body.Verifiers); n != 0 {
			return fmt.Errorf("%s: profile 1: block body carries verifiers: %d", file, n)
		}
		if body.ZkProof != nil {
			return fmt.Errorf("%s: profile 1: block body carries a fifth slot: %d bytes", file, len(body.ZkProof))
		}
	}
	return nil
}

// nextTxRoot is the consensus transactions root of blk. block.TxRootAt
// (BlockValidator.validateBodyTxs) reads process globals that NewBlockChain
// sets from the chain config; init-snapshot imports before any BlockChain
// exists, when they still hold their zero values. On profile 1 the rule is
// fixed (A12): the Ethereum transactions trie, no BLAKE3 root -- exactly
// what TxRootAt computes once NewBlockChain has set UseEthereumTxRoot (QMDB
// scheme) and TxRootBlake3Time = 0 (txRootBlake3Time on profile 1). It is
// computed here from that rule, so the check does not depend on the globals.
// Other chains keep TxRootAt.
func nextTxRoot(cfg *params.ChainConfig, blk *block.Block) types.Hash {
	if cfg.IsProfile1() {
		return hash.DeriveShaErigon(transaction.EthTransactions(blk.Transactions()))
	}
	return block.TxRootAt(blk.Transactions(), blk.Time())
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
// applied, the applied marker is above P).
//
// When the insert fails, or leaves P+1 unapplied, the stored block is
// deleted (DropStoredNextBlock): every path that takes P+1 from a peer --
// push, gossip, the passive parent fetch, catch-up -- skips a block that is
// already stored, so a stored but unexecuted P+1 would never be replaced,
// and RPC would serve it by hash unexecuted. The error is logged and
// returned; the node keeps running and takes P+1 from a peer.
func InsertStoredNextBlock(ctx context.Context, bc AuthorizedInserter, db kv.RwDB, logger log.Logger) (bool, error) {
	if logger == nil {
		logger = log.New()
	}
	var blk *block.Block
	if err := db.View(ctx, func(tx kv.Tx) error {
		var err error
		blk, err = StoredNextBlock(tx)
		return err
	}); err != nil {
		logger.Error("snapshot bundle: reading the stored next block failed", "err", err)
		return false, err
	}
	if blk == nil {
		return false, nil
	}
	number := blk.Number64().Uint64()
	_, err := bc.InsertChainAuthorized([]block.IBlock{blk})
	if err == nil {
		// A nil insert error is not evidence of execution (a future-queued
		// block returns nil too): check the applied marker.
		var applied bool
		if verr := db.View(ctx, func(tx kv.Tx) error {
			n, h, ok, err := rawdb.ReadQMDBApplied(tx)
			applied = err == nil && ok && n == number && types.Hash(h) == blk.Hash()
			return err
		}); verr != nil || !applied {
			err = fmt.Errorf("block %d %x is not the applied head after the insert (%v)", number, blk.Hash(), verr)
		}
	}
	if err != nil {
		if derr := DropStoredNextBlock(ctx, bc, db, blk); derr != nil {
			logger.Error("snapshot bundle: the stored next block did not execute and could not be removed; the node needs a peer and an operator", "number", number, "hash", blk.Hash(), "err", err, "removeErr", derr)
			return false, fmt.Errorf("%w (removing the stored block: %v)", err, derr)
		}
		logger.Error("snapshot bundle: the stored next block did not execute; removed it, a peer will supply it", "number", number, "hash", blk.Hash(), "err", err)
		return false, err
	}
	logger.Info("snapshot bundle: executed the stored next block", "number", number, "hash", blk.Hash(), "txs", len(blk.Transactions()))
	return true, nil
}

// DropStoredNextBlock deletes the stored, unexecuted block P+1 in one write
// transaction (rawdb.DeleteNonCanonicalBlock: it is not canonical, so no
// canonical row is touched) and drops it from the chain's caches when the
// chain has them, so every path treats it as missing. It refuses a block
// that is applied.
func DropStoredNextBlock(ctx context.Context, bc any, db kv.RwDB, blk *block.Block) error {
	number := blk.Number64().Uint64()
	if err := db.Update(ctx, func(tx kv.RwTx) error {
		if n, h, ok, err := rawdb.ReadQMDBApplied(tx); err != nil {
			return err
		} else if ok && n >= number {
			return fmt.Errorf("the applied head is block %d %x, at or above block %d; not removing it", n, h, number)
		}
		return rawdb.DeleteNonCanonicalBlock(tx, blk.Hash(), number)
	}); err != nil {
		return err
	}
	if f, ok := bc.(interface{ ForgetStoredBlock(types.Hash) }); ok {
		f.ForgetStoredBlock(blk.Hash())
	}
	return nil
}

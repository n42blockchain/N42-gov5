// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// txlookup_repair.go fills TxLookup rows that canonical blocks are missing.
//
// A HotStuff commit used to index only the block it committed. An ancestor its
// canonical walk made canonical -- a block whose own commit was lost to a
// crash between its import and that commit -- was never indexed, so its
// transactions stayed unfindable by hash for good. The commit path is fixed;
// this repairs datadirs that already lost rows.
//
// The check is cheap: one lookup per transaction-bearing block, on the
// block's first transaction, which costs one stored transaction decode, not a
// body. Only a block whose first transaction does not resolve to it is read
// in full and re-indexed. A block's rows are written in one transaction, so a
// block is either fully indexed or not at all.

package rawdb

import (
	"context"
	"encoding/binary"
	"fmt"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// txLookupRepairedKey records the highest block a completed repair scan
// covered, in modules.ChainConfig. A later scan resumes above it: blocks
// committed since then were indexed by the fixed commit path.
var txLookupRepairedKey = []byte("txlookup-repaired-to")

// txLookupRepairChunk is how many blocks one read transaction scans. Short
// read transactions keep MDBX free to reuse pages while a long scan runs
// beside a live node.
const txLookupRepairChunk = 1024

// TxLookupRepairStats reports what a repair scan did.
type TxLookupRepairStats struct {
	Scanned       uint64 // canonical blocks looked at
	FilledBlocks  uint64 // blocks re-indexed
	FilledEntries uint64 // rows that were missing or pointed elsewhere
	Took          time.Duration
}

// ReadTxLookupRepaired returns the highest block a completed repair covered.
func ReadTxLookupRepaired(db kv.Getter) (uint64, bool) {
	v, err := db.GetOne(modules.ChainConfig, txLookupRepairedKey)
	if err != nil || len(v) != 8 {
		return 0, false
	}
	return binary.BigEndian.Uint64(v), true
}

func writeTxLookupRepaired(db kv.Putter, n uint64) error {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], n)
	return db.Put(modules.ChainConfig, txLookupRepairedKey, buf[:])
}

// txLookupResolvesTo reports whether txHash's lookup names block n. It asks
// the installed resolver (tail tier, segments) first, as a reader would.
func txLookupResolvesTo(tx kv.Getter, txHash types.Hash, n uint64) (bool, error) {
	got, err := ReadTxLookupEntry(tx, txHash)
	if err != nil {
		return false, err
	}
	return got != nil && *got == n, nil
}

// firstTxHash returns the hash of block (hash, n)'s first transaction, or
// false for an empty or missing body. It decodes one stored transaction;
// only a body in the sealed era store is assembled in full.
func firstTxHash(tx kv.Getter, hash types.Hash, n uint64) (types.Hash, bool, error) {
	// ReadBody does not decode transactions; it resolves the stored range
	// (one system slot on each side) the same way a full read does.
	if b, base, amount := ReadBody(tx, hash, n); b != nil {
		if amount == 0 {
			return types.Hash{}, false, nil
		}
		t, err := CanonicalTxnByID(tx, base)
		if err != nil {
			return types.Hash{}, false, err
		}
		if t == nil {
			return types.Hash{}, false, nil
		}
		return t.Hash(), true, nil
	}
	body := ReadCanonicalBodyWithTransactions(tx, hash, n)
	if body == nil || len(body.Txs) == 0 {
		return types.Hash{}, false, nil
	}
	return body.Txs[0].Hash(), true, nil
}

// RepairTxLookup scans canonical blocks [from, to] and writes the TxLookup
// rows of every transaction-bearing block whose first transaction does not
// resolve to it. On success it records to as repaired when the scan joins the
// range already repaired. It stops early, with ctx's error, when ctx is
// cancelled; the marker then stays where it was.
func RepairTxLookup(ctx context.Context, db kv.RwDB, from, to uint64) (TxLookupRepairStats, error) {
	var st TxLookupRepairStats
	t0 := time.Now()
	defer func() { st.Took = time.Since(t0) }()
	if from == 0 {
		from = 1 // genesis carries no transactions
	}
	if from > to {
		return st, nil
	}
	for lo := from; lo <= to; {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		hi := lo + txLookupRepairChunk - 1
		if hi > to || hi < lo {
			hi = to
		}
		var missing []repairNumHash
		if err := db.View(ctx, func(tx kv.Tx) error {
			for n := lo; n <= hi; n++ {
				h, err := ReadCanonicalHash(tx, n)
				if err != nil {
					return err
				}
				if h == (types.Hash{}) {
					continue
				}
				st.Scanned++
				first, ok, err := firstTxHash(tx, h, n)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
				if hit, err := txLookupResolvesTo(tx, first, n); err != nil {
					return err
				} else if !hit {
					missing = append(missing, repairNumHash{n, h})
				}
			}
			return nil
		}); err != nil {
			return st, err
		}
		if len(missing) > 0 {
			if err := db.Update(ctx, func(tx kv.RwTx) error {
				for _, m := range missing {
					blk := ReadBlock(tx, m.hash, m.num)
					if blk == nil {
						continue
					}
					filled := uint64(0)
					for _, t := range blk.Transactions() {
						hit, err := txLookupResolvesTo(tx, t.Hash(), m.num)
						if err != nil {
							return err
						}
						if !hit {
							filled++
						}
					}
					WriteTxLookupEntries(tx, blk)
					st.FilledBlocks++
					st.FilledEntries += filled
				}
				return nil
			}); err != nil {
				return st, err
			}
		}
		if hi == to {
			break
		}
		lo = hi + 1
	}
	// The marker only advances over a contiguous scan: a partial range above
	// it must not let a later resume skip the blocks below.
	if err := db.Update(ctx, func(tx kv.RwTx) error {
		prev, ok := ReadTxLookupRepaired(tx)
		if !ok {
			prev = 0
		}
		if from > prev+1 || to <= prev {
			return nil
		}
		return writeTxLookupRepaired(tx, to)
	}); err != nil {
		return st, err
	}
	st.Took = time.Since(t0)
	log.Info(fmt.Sprintf("txlookup repair: scanned %d blocks, filled %d entries in %d blocks",
		st.Scanned, st.FilledEntries, st.FilledBlocks), "from", from, "to", to, "took", st.Took)
	return st, nil
}

type repairNumHash struct {
	num  uint64
	hash types.Hash
}

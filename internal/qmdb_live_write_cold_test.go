// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"crypto/ecdsa"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
)

// sealedTwigZeroRows counts the qmdbEntries rows of twig 0.
func sealedTwigZeroRows(t *testing.T, db kv.RwDB) int {
	t.Helper()
	n := 0
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		return tx.ForEach(qmdb.EntryTable, nil, func(k, _ []byte) error {
			if len(k) == 8 && binary.BigEndian.Uint64(k) < qmdb.TwigSize {
				n++
			}
			return nil
		})
	}))
	return n
}

// TestImportFlushReclaimsSealedGenesisTwigRows guards the import write path
// of main a889f8893 on the perf line. The genesis alloc fills twig 0 (sealed at
// init, its blob on disk), the live tree is loaded from disk, and imported
// blocks overwrite twig-0 accounts. The import executes on a read tx that
// evmRecord rolls back before writeBlockWithState runs; the write points the
// tree's cold reader at its own tx so FlushTo's dead-row reclaim can read leaf
// blobs and entry rows. The twig-0 dead rows must be reclaimed. On this line
// the reload marks hydrated twigs blobOnDisk and e83120224 trusts blobs the
// tree committed, so this passes with or without the write-tx re-point: it
// pins the end-to-end behaviour rather than reproducing the main-line fault.
//
// It counts single entry rows, so it always runs on that form; the pack form's
// reclaim has its own tests in lib/qmdb.
func TestImportFlushReclaimsSealedGenesisTwigRows(t *testing.T) {
	defer qmdb.SetEntryPackForTest(false)()
	keys := make([]*ecdsa.PrivateKey, qmdb.TwigSize+60)
	for i := range keys {
		k, err := crypto.GenerateKey()
		require.NoError(t, err)
		keys[i] = k
	}
	lc := newLagChainKeys(t, keys)
	before := sealedTwigZeroRows(t, lc.db)
	require.Equal(t, qmdb.TwigSize, before, "genesis must fill twig 0")

	// Twelve senders and twelve recipients: with 2048 of the ~2110 genesis
	// accounts in twig 0, the blocks overwrite many twig-0 rows.
	parent := lc.bc.CurrentBlock().Header().(*block.Header)
	for b := 0; b < 4; b++ {
		var txs []*transaction.Transaction
		for i := 0; i < 3; i++ {
			from := 3*b + i
			txs = append(txs, lc.transfer(from, 0, lc.addrs[100+from], 1))
		}
		blk := lc.build(parent, byte(b), txs...)
		lc.insert(blk)
		parent = blk.Header().(*block.Header)
	}
	after := sealedTwigZeroRows(t, lc.db)
	t.Logf("twig-0 rows: before %d after %d", before, after)
	require.Less(t, after, before, "dead twig-0 rows were kept: the import flush read through a finished tx")
}

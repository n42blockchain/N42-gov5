// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/lib/kv"
)

// ErrUnindexedReceiptsInLogIndexCoverage is returned when receipts with logs
// would be stored for a block at or above the log index coverage marker
// without that block's index rows. eth_getLogs answers such a block from
// the index alone and would silently miss its logs.
var ErrUnindexedReceiptsInLogIndexCoverage = errors.New("receipts with logs written inside the log index coverage without index rows")

// CheckUnindexedReceipts is the write-time guard for writers of receipts
// outside the live insert path (which keeps the index): it errors when the
// coverage marker exists and blockNum >= marker. A writer that also writes
// the block's index rows (WriteLogIndex) in the same transaction does not
// call it. Without a marker, or below it, eth_getLogs scans receipts, so
// unindexed receipts are served correctly and the write is allowed.
func CheckUnindexedReceipts(tx kv.Getter, blockNum uint64) error {
	from, ok, err := ReadLogIndexedFrom(tx)
	if err != nil {
		return err
	}
	if ok && blockNum >= from {
		return fmt.Errorf("%w: block %d, log index covers blocks from %d", ErrUnindexedReceiptsInLogIndexCoverage, blockNum, from)
	}
	return nil
}

// WriteReceiptsUnindexed stores a block's receipts without log index rows,
// for writers outside the live insert path. It refuses (CheckUnindexedReceipts)
// when the receipts carry logs and the block is inside the log index
// coverage; receipts without logs need no index rows and are always written.
func WriteReceiptsUnindexed(tx kv.RwTx, number uint64, receipts block.Receipts) error {
	for _, r := range receipts {
		if r != nil && len(r.Logs) > 0 {
			if err := CheckUnindexedReceipts(tx, number); err != nil {
				return err
			}
			break
		}
	}
	return WriteReceipts(tx, number, receipts)
}

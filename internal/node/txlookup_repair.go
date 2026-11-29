// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"context"
	"os"
	"strconv"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// txLookupRepairInlineBlocks is the largest scan run before startup goes on.
// The check decodes one stored transaction per block, so this is well under a
// second; a longer range runs in the background instead.
const txLookupRepairInlineBlocks = 4096

// startTxLookupRepair fills TxLookup rows that canonical blocks up to head are
// missing (see modules/rawdb/txlookup_repair.go). It resumes above the last
// completed scan, so after the first run it covers only the blocks committed
// since. A short range is repaired before it returns; a long one runs in the
// background, off consensus, and the returned channel closes when it ends.
// Call it after the tail tier's resolver is installed: blocks that tier
// answers for are found there and left alone. N42_TXLOOKUP_REPAIR=0 skips it.
func startTxLookupRepair(ctx context.Context, db kv.RwDB, head uint64) <-chan struct{} {
	done := make(chan struct{})
	if v, err := strconv.ParseBool(os.Getenv("N42_TXLOOKUP_REPAIR")); err == nil && !v {
		close(done)
		return done
	}
	from := uint64(1)
	_ = db.View(ctx, func(tx kv.Tx) error {
		if n, ok := rawdb.ReadTxLookupRepaired(tx); ok {
			from = n + 1
		}
		return nil
	})
	if from > head {
		close(done)
		return done
	}
	run := func() {
		defer close(done)
		if _, err := rawdb.RepairTxLookup(ctx, db, from, head); err != nil && ctx.Err() == nil {
			log.Warn("txlookup repair failed; it resumes on the next start", "from", from, "to", head, "err", err)
		}
	}
	if head-from+1 <= txLookupRepairInlineBlocks {
		run()
		return done
	}
	log.Info("txlookup repair: scanning in the background", "from", from, "to", head)
	go run()
	return done
}

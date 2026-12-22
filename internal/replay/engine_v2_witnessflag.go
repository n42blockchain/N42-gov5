// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"context"

	"github.com/n42blockchain/N42/lib/kv"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
)

// blockWitnessFlagKey (QMDBMeta) records the --block-witness value the target
// was last written with: one byte, 0x00 (off) or 0x01 (on). Absence means
// "unknown" (a target written before the key existed); every reader tolerates
// it. Resuming with the opposite value leaves a partial BlockWitness table,
// so that is warned about.
var blockWitnessFlagKey = []byte("block_witness_flag")

// recordBlockWitnessFlag runs applyBlockWitnessFlag in its own write
// transaction on the target database.
func (e *EngineV2) recordBlockWitnessFlag(ctx context.Context) error {
	return e.dstDB.Update(ctx, func(tx kv.RwTx) error {
		_, err := applyBlockWitnessFlag(tx, e.log, e.cfg.WriteBlockWitness)
		return err
	})
}

// applyBlockWitnessFlag compares the recorded flag with the current one,
// warns once when they differ, and stores the current value when the key is
// missing or different. It reports whether it warned.
func applyBlockWitnessFlag(tx kv.RwTx, lg log2.Logger, witness bool) (bool, error) {
	cur := byte(0)
	if witness {
		cur = 1
	}
	have, err := tx.GetOne(modules.QMDBMeta, blockWitnessFlagKey)
	if err != nil {
		return false, err
	}
	if len(have) == 1 && have[0] == cur {
		return false, nil
	}
	warned := false
	if len(have) == 1 {
		warned = true
		lg.Warn("replay-v2: resuming with a different --block-witness value than the target was written with; the BlockWitness table will cover only part of the blocks",
			"recorded", have[0] == 1, "now", cur == 1)
	}
	return warned, tx.Put(modules.QMDBMeta, blockWitnessFlagKey, []byte{cur})
}

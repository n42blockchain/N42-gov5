// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// CP1 section 6: a validator started from a snapshot bundle has no
// consensus journal, and q -- the highest view of any verified certificate
// in the bundle -- is a hard lower bound on its vote floor: the node
// refuses any floor below VAT(q + 1) (V14-1 tenure amendment; q + 2 at
// tenure 1), whether the operator gives it (--consensus.vote-floor) or
// V14-1 derives it (VAT(N0)). init-snapshot records q; the node reads it at
// every start.

package hotstuff

import (
	"encoding/binary"
	"fmt"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// cp1AnchorViewKey holds q (u64 LE) in the HotStuffState table.
var cp1AnchorViewKey = []byte("cp1_anchor_view")

// WriteCP1AnchorView records q, the highest verified certificate view of the
// snapshot bundle this datadir was initialised from (CP1 section 6).
func WriteCP1AnchorView(tx kv.RwTx, q uint64) error {
	return tx.Put(modules.HotStuffState, cp1AnchorViewKey, binary.LittleEndian.AppendUint64(nil, q))
}

// ReadCP1AnchorView returns q and whether the datadir started from a bundle.
// A record of the wrong length is refused (the bound must not silently
// vanish).
func ReadCP1AnchorView(tx kv.Getter) (uint64, bool, error) {
	v, err := tx.GetOne(modules.HotStuffState, cp1AnchorViewKey)
	if err != nil {
		return 0, false, err
	}
	if v == nil {
		present, err := tx.Has(modules.HotStuffState, cp1AnchorViewKey)
		if err != nil || !present {
			return 0, false, err
		}
	}
	if len(v) != 8 {
		return 0, false, fmt.Errorf("cp1 anchor view record: %d bytes, want 8", len(v))
	}
	return binary.LittleEndian.Uint64(v), true, nil
}

// CP1MinFloor is the hard lower bound VAT(q + 1) under the chain's rule:
// the bundle's QC of view q enters q + 1, and the key may have signed up to
// VAT of that (q + 2 at tenure 1). Saturating.
func CP1MinFloor(q uint64, rule EnterRule) ViewNumber {
	if q+1 < q {
		return ^ViewNumber(0)
	}
	return rule.VAT(q + 1)
}

// EnterRuleForChain is the view-entry rule a hotstuff engine on this chain
// runs with (the adapter's tenure, epoch length and rotate-on-timeout
// setting), for callers that have the chain config but no engine, e.g. the
// snapshot import reporting CP1MinFloor. TestEnterRuleForChainMatchesEngine
// keeps it equal to ConsensusEngine.EnterRule.
func EnterRuleForChain(chainConfig *params.ChainConfig) EnterRule {
	cfg := chainConfig.HotStuff
	rule := EnterRule{Tenure: 1}
	if cfg != nil {
		rule.Tenure = max(cfg.LeaderTenure, 1)
		rule.EpochLength = cfg.EpochLength
	}
	if on, from := rotateOnTimeoutFor(chainConfig, cfg); on {
		rule.Rotate, rule.RotateFrom = true, from
	}
	return rule
}

// CheckCP1OperatorFloor refuses an operator floor below VAT(q + 1) (CP1
// ruling 3, tenure amendment).
func CheckCP1OperatorFloor(operatorFloor, q uint64, rule EnterRule) error {
	if min := CP1MinFloor(q, rule); operatorFloor < min {
		return fmt.Errorf("consensus.vote-floor %d is below VAT(q + 1) = %d (q = %d, the highest verified certificate view of the snapshot bundle; CP1 section 6)",
			operatorFloor, min, q)
	}
	return nil
}

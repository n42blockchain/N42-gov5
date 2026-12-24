// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"fmt"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// storedAnchorKey holds, in the HotStuffState table, the anchor that this datadir was
// installed with: its commit QC and its headers above the pivot, in the encoding of
// EncodeAnchor. It tells a member the view its first committed head counts with. The record
// of CP1's q is apart from it and is for the vote floor alone.
//
// The headers are not in the header table: HasBlock of the chain asks for the header only, so
// a header without a body there would have the block taken for known, and no peer's copy of
// it would be executed.
var storedAnchorKey = []byte("cp1_anchor_commit")

// storeAnchor writes the part of a above pivot. a was verified.
func storeAnchor(tx kv.RwTx, a *Anchor, pivot uint64) error {
	above := &Anchor{QC: a.QC}
	for _, h := range a.Headers {
		if h.Number.Uint64() <= pivot {
			break // highest first
		}
		above.Headers = append(above.Headers, h)
	}
	enc, err := EncodeAnchor(above)
	if err != nil {
		return err
	}
	return tx.Put(modules.HotStuffState, storedAnchorKey, enc)
}

// ReadStoredAnchor returns the stored anchor, nil on a datadir without one. The caller
// verifies it.
func ReadStoredAnchor(tx kv.Getter) (*Anchor, error) {
	v, err := tx.GetOne(modules.HotStuffState, storedAnchorKey)
	if err != nil || len(v) == 0 {
		return nil, err
	}
	a, err := DecodeAnchor(v)
	if err != nil {
		return nil, fmt.Errorf("stored snapshot anchor: %w", err)
	}
	return a, nil
}

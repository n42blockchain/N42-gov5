// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"sync"

	"github.com/n42blockchain/N42/modules/state"
)

// creditIndexReadLog remembers what the last import line has reported.
type creditIndexReadLog struct {
	mu                sync.Mutex
	live, index, base uint64
}

// creditIndexLogFields are N42_PREHOOK_CREDIT_INDEX's fields of the import
// line:
//
//	fIdx         the credits this block's root kept in the index (0: the map)
//	fIdxBuild    the index's build, its checks included (part of fSort)
//	fIdxRefused  roots whose credits were unfit for the index, since start: 0
//	idxRdMap, idxRdIdx, idxRdNone
//	             account reads since the previous line, by any child, of
//	             post-states with an index: answered by the map, by the index,
//	             by neither. One address in sixteen is counted.
func (bc *BlockChain) creditIndexLogFields(rp state.RootPrepPhases) []interface{} {
	_, refused := state.CreditIndexStats()
	live, index, base := state.CreditIndexReads()
	l := &bc.creditReads
	l.mu.Lock()
	dl, di, db := live-l.live, index-l.index, base-l.base
	l.live, l.index, l.base = live, index, base
	l.mu.Unlock()
	return []interface{}{"fIdx", rp.Credits, "fIdxBuild", rp.CredIndex, "fIdxRefused", refused,
		"idxRdMap", dl, "idxRdIdx", di, "idxRdNone", db}
}

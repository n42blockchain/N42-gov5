// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package txspool

import (
	"bytes"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/common/length"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// Canonical-head account reads for Profile 1.
//
// Under deferred execution a node applies a proposal (QMDB applied marker at
// N) before it is committed, and a proposal that is then refused stays
// applied until the next sibling unwinds it. The latest account state (plain
// Account table, or the QMDB source behind modules.ReadLatestAccount) is then
// the applied head's post-state, ahead of the canonical head. A pool reading
// it refuses an operator's same-nonce replacement with "nonce too low" while
// eth_getTransactionCount("latest") still reports the old nonce (gasstall
// ROUND.md, side finding S1).
//
// The fix reads the canonical head's post-state instead: the applied blocks
// above the fork point with the canonical chain are peeled off through their
// account changesets, which every applied block carries (the branch-switch
// unwind rewinds through the same rows). The span is resolved from two
// GetOne reads per read transaction and cached by (applied marker, head
// hash); when applied == head, the common case, nothing else is read.

// appliedSpanWalkLimit bounds the walk from the applied head back to the
// canonical chain. It matches the QMDB undo window: an applied branch deeper
// than that cannot be unwound either.
const appliedSpanWalkLimit = 256

// appliedSpan is the resolved set of applied-but-not-canonical blocks for one
// (applied marker, canonical head) pair.
type appliedSpan struct {
	appliedNum  uint64
	appliedHash types.Hash
	headHash    types.Hash
	// blocks lists the applied blocks above the fork point, ascending. Nil
	// means the latest state is the canonical head's (or the best available).
	blocks []uint64
}

// canonicalView caches the last resolved span.
type canonicalView struct {
	span atomic.Pointer[appliedSpan]
}

// blocksToPeel returns the applied blocks whose effects must be removed from
// the latest state to obtain the canonical head's post-state. It returns nil
// whenever the latest state already is that state, or when the span cannot
// be resolved (then the reader falls back to the latest state, the old
// behaviour).
func (v *canonicalView) blocksToPeel(tx kv.Tx) []uint64 {
	an, ah, ok, err := rawdb.ReadQMDBApplied(tx)
	if err != nil || !ok {
		return nil
	}
	headHash := rawdb.ReadHeadBlockHash(tx)
	if types.Hash(ah) == headHash || headHash == (types.Hash{}) {
		return nil
	}
	if s := v.span.Load(); s != nil && s.appliedNum == an && s.appliedHash == types.Hash(ah) && s.headHash == headHash {
		return s.blocks
	}
	s := &appliedSpan{appliedNum: an, appliedHash: ah, headHash: headHash}
	s.blocks = resolveAppliedSpan(tx, an, ah, headHash)
	v.span.Store(s)
	return s.blocks
}

// resolveAppliedSpan walks the applied lineage back to the first block that
// is canonical at or below the canonical head (the fork point) and returns
// the applied blocks above it, ascending.
func resolveAppliedSpan(tx kv.Tx, an uint64, ah types.Hash, headHash types.Hash) []uint64 {
	headNum := rawdb.ReadHeaderNumber(tx, headHash)
	if headNum == nil {
		return nil
	}
	cur, curN := ah, an
	var peel []uint64
	for i := 0; ; i++ {
		if curN <= *headNum {
			ch, err := rawdb.ReadCanonicalHash(tx, curN)
			if err != nil {
				return nil
			}
			if ch == cur {
				break // fork point
			}
		}
		if i >= appliedSpanWalkLimit || curN == 0 {
			log.Debug("txpool: applied branch not resolvable against the canonical head; reading the latest state",
				"appliedHead", an, "canonicalHead", *headNum)
			return nil
		}
		hdr := rawdb.ReadHeader(tx, cur, curN)
		if hdr == nil {
			return nil
		}
		peel = append(peel, curN)
		cur = hdr.ParentHash
		curN--
	}
	if len(peel) == 0 {
		return nil // applied head is canonical (at or below the head)
	}
	// Deferred catch-up history keeps changesets in a staged table; do not
	// guess around it, read the latest state as before.
	// peel is descending here: peel[0] is the highest block.
	if from, to, ok, err := changeset.StagedRange(tx); err != nil || (ok && peel[0] >= from && peel[len(peel)-1] <= to) {
		return nil
	}
	// peel was collected top-down; return it ascending.
	for i, j := 0, len(peel)-1; i < j; i, j = i+1, j-1 {
		peel[i], peel[j] = peel[j], peel[i]
	}
	return peel
}

// accountReader reads encoded accounts at the canonical head inside one read
// transaction.
type accountReader struct {
	tx     kv.Tx
	blocks []uint64
	cs     kv.CursorDupSort
}

func newAccountReader(tx kv.Tx, blocks []uint64) (*accountReader, error) {
	r := &accountReader{tx: tx, blocks: blocks}
	if len(blocks) > 0 {
		c, err := tx.CursorDupSort(modules.AccountChangeSet)
		if err != nil {
			return nil, err
		}
		r.cs = c
	}
	return r, nil
}

func (r *accountReader) close() {
	if r.cs != nil {
		r.cs.Close()
	}
}

// read returns the encoded account as of the canonical head: the pre-value
// recorded by the lowest peeled block that touched addr, else the latest
// value. An empty result means the account does not exist.
func (r *accountReader) read(addr []byte) ([]byte, error) {
	for _, n := range r.blocks {
		if changeset.Packed() {
			v, ok, err := changeset.FindAccountPacked(r.tx, n, addr)
			if err != nil {
				return nil, err
			}
			if ok {
				return v, nil
			}
			continue
		}
		v, err := r.cs.SeekBothRange(modules.EncodeBlockNumber(n), addr)
		if err != nil {
			return nil, err
		}
		if len(v) >= length.Addr && bytes.Equal(v[:length.Addr], addr) {
			return v[length.Addr:], nil
		}
	}
	if len(r.blocks) > 0 {
		logPeelMiss(r.blocks, addr)
	}
	return modules.ReadLatestAccount(r.tx, addr)
}

// peelMissLogInterval bounds how often logPeelMiss emits; peelMissLastLog
// holds the UnixNano of the last emitted line.
const peelMissLogInterval = time.Second

var peelMissLastLog atomic.Int64

// logPeelMiss records, at most once per peelMissLogInterval, that no peeled
// block's AccountChangeSet had a row for addr, so the read fell through to
// the latest value. Diagnostic only; it does not change the result.
func logPeelMiss(blocks []uint64, addr []byte) {
	now := time.Now().UnixNano()
	last := peelMissLastLog.Load()
	if now-last < int64(peelMissLogInterval) || !peelMissLastLog.CompareAndSwap(last, now) {
		return
	}
	log.Debug("txpool: no AccountChangeSet row for address in peeled blocks; reading the latest value",
		"fromBlock", blocks[0], "toBlock", blocks[len(blocks)-1], "peeled", len(blocks),
		"address", types.BytesToAddress(addr))
}

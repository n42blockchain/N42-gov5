// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"bytes"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/params"
)

// The prepared write from the hoist's look-ups (N42_PREP_FROM_HOIST, default off).
//
// With the plain Account table off and the account changes packed, all that a
// credited account leaves in the prepared write is one entry: its address and its
// old value. The hoist (finalize_hoist.go) has looked these accounts up already,
// in address order and beside the execution. With the switch on it keeps the
// entry of each, encoded from the account as read, before it is normalised. The
// prepared write then merges the entries of the credits the root took from the
// hoist with the changes of the live objects, and makes no object, log or map
// for them. Everything else goes the old way through the shards: live objects,
// credits the hoist didn't know or didn't find, credits that change nothing.
//
// The rows are the ones the old way makes, with the same pack borders. When the
// write transaction has to replay the block's calls instead (a created address
// with storage in the store), those of the credits are made from the entries. A
// block whose credits changed in number since the root takes the old way.
var prepFromHoist = os.Getenv("N42_PREP_FROM_HOIST") == "1"

// PrepFromHoistOn reports N42_PREP_FROM_HOIST.
func PrepFromHoistOn() bool { return prepFromHoist }

// SetPrepFromHoistForTest switches N42_PREP_FROM_HOIST and returns the restore.
func SetPrepFromHoistForTest(on bool) func() {
	prev := prepFromHoist
	prepFromHoist = on
	return func() { prepFromHoist = prev }
}

var prepHoistUsed, prepHoistOld atomic.Uint64

// PrepFromHoistStats returns how many prepared writes used the hoist's entries,
// and how many with the switch on took the old way, blocks without a hoist
// included (since start).
func PrepFromHoistStats() (used, old uint64) { return prepHoistUsed.Load(), prepHoistOld.Load() }

// hoistOldValues are the pack entries of the hoist's credits.
type hoistOldValues struct {
	per   int
	parts []hoistOldPart     // of per credits each
	taken []*BalanceIncrease // by credit: set by the root when it took the entry's base
	// Set by the root: its pending credits without a taken entry, and the size of
	// balanceInc.
	others  []types.Address
	credits int
}

type hoistOldPart struct {
	buf []byte
	end []uint32 // where the entry of each credit ends in buf
}

func (o *hoistOldValues) init(n, per int) {
	o.per = per
	o.parts = make([]hoistOldPart, (n+per-1)/per)
	o.taken = make([]*BalanceIncrease, n)
}

// add keeps the entry of credit i, whose account was read as base. Each part is
// filled by one goroutine, in order.
func (o *hoistOldValues) add(i int, addr types.Address, base *account.StateAccount, found bool) {
	p := &o.parts[i/o.per]
	if p.end == nil {
		p.end = make([]uint32, 0, o.per)
		p.buf = make([]byte, 0, o.per*40)
	}
	if found {
		// As ChangeSetWriter.UpdateAccountData: nothing for an absent account.
		n := 0
		if base != nil && base.Initialised {
			n = base.EncodingLengthForStorageV2()
		}
		p.buf = changeset.AppendEntry(p.buf, addr[:], hoistZeros[:n])
		if n > 0 {
			base.EncodeForStorageV2(p.buf[len(p.buf)-n:])
		}
	}
	p.end = append(p.end, uint32(len(p.buf)))
}

// hoistZeros is longer than any encoded account: 1 + 10 + 33 + 32 bytes.
var hoistZeros [96]byte

func (o *hoistOldValues) entry(i int) []byte {
	p, k := &o.parts[i/o.per], i%o.per
	lo := uint32(0)
	if k > 0 {
		lo = p.end[k-1]
	}
	return p.buf[lo:p.end[k]]
}

// prepareFromHoist is prepareStateWriteShards from the hoist's entries. ok is
// false when the block must take the old way; the state is then as it was, but
// that pending credits of live objects may have been folded, as they would be.
func prepareFromHoist(ibs *IntraBlockState, rules *params.Rules, number uint64, shards int) (p *PreparedStateWrite, ok bool, err error) {
	h := ibs.hoistOld
	ibs.hoistOld = nil
	if !prepFromHoist {
		return nil, false, nil
	}
	t0 := time.Now()
	if h == nil || !ibs.hoistOldUsable(h, number) {
		prepHoistOld.Add(1)
		return nil, false, nil
	}
	var ph PrepPhases
	deferred, err := ibs.loadHoistOthers(h, shards, &ph)
	if err != nil {
		return nil, true, err
	}
	logs, err := ibs.commitBlockShardsLoaded(rules, shards, &ph, t0, deferred)
	if err != nil {
		return nil, true, err
	}
	tEnc := time.Now()
	parts := make([]preparedShard, shards)
	var wg sync.WaitGroup
	for k := range parts {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			sh := &parts[k]
			pw := &PlainStateWriter{db: &sh.rows, csw: NewChangeSetWriterPlain(nil, number)}
			cw := &createCheckWriter{PlainStateWriter: pw, rows: &sh.rows}
			if sh.err = logs[k].Replay(cw); sh.err != nil {
				return
			}
			sh.wroteBefore = cw.wroteBefore
			live, err := pw.csw.GetAccountChanges()
			if err != nil {
				sh.err = err
				return
			}
			sort.Sort(live)
			var credited int
			if sh.acct, credited, sh.err = h.mergePacks(number, k, shards, live.Changes); sh.err != nil {
				return
			}
			sh.stor, sh.err = pw.csw.encodeStorageChanges()
			sh.nAccts, sh.nSlots = pw.csw.ChangedCounts()
			sh.nAccts += credited
			sh.taken = credited
		}(k)
	}
	wg.Wait()
	tMerge := time.Now()
	ph.Encode = tMerge.Sub(tEnc)
	p = &PreparedStateWrite{fast: true}
	for k, l := range logs {
		if l.NeedsStore() {
			p.shardLogs, p.hoisted = logs, h
			p.creates = append(p.creates, l.creates...)
		}
		if parts[k].wroteBefore {
			p.fast = false
		}
	}
	var nRows, nAcct, nStor int
	for k := range parts {
		if parts[k].err != nil {
			return nil, true, parts[k].err
		}
		nRows += len(parts[k].rows.rows)
		nAcct += len(parts[k].acct)
		nStor += len(parts[k].stor)
	}
	p.rows.rows = make([]stateRow, 0, nRows)
	p.acct = make([]ChangeSetRow, 0, nAcct)
	if nStor > 0 {
		p.stor = make([]ChangeSetRow, 0, nStor)
	}
	for k := range parts {
		p.rows.rows = append(p.rows.rows, parts[k].rows.rows...)
		p.acct = append(p.acct, parts[k].acct...)
		p.stor = append(p.stor, parts[k].stor...)
		p.nAccts += parts[k].nAccts
		p.nSlots += parts[k].nSlots
		ph.Taken += parts[k].taken
	}
	ph.Pending += ph.Taken
	ph.Merge = time.Since(tMerge)
	p.phases = ph
	prepHoistUsed.Add(1)
	return p, true, nil
}

// hoistOldUsable reports whether the block's prepared write can use h's entries.
// A live object that owes a pending credit gets it, as in commitBlockShards.
func (sdb *IntraBlockState) hoistOldUsable(h *detachHoist, number uint64) bool {
	if number == 0 || !(HistoryIndexDisabled() || HistoryIndexDeferred()) || !changeset.Packed() ||
		!modules.PlainAccountWriteSkipped() || len(sdb.balanceInc) != h.old.credits ||
		(sdb.snap != nil && sdb.snap.CanWrite()) {
		return false
	}
	for _, addr := range h.old.others {
		if sdb.balanceInc[addr] == nil {
			return false
		}
	}
	for addr := range sdb.storageWipes {
		if sdb.stateObjects[addr] == nil {
			return false // a credit would carry the wipe
		}
	}
	var owed []types.Address
	for addr := range sdb.stateObjects {
		if bi := sdb.balanceInc[addr]; bi != nil && !bi.transferred {
			owed = append(owed, addr)
		}
	}
	sortAddresses(owed)
	for _, addr := range owed {
		sdb.getStateObject(addr)
	}
	return true
}

// loadHoistOthers reads the accounts of the pending credits without an entry of
// h, by shard and in address order.
func (sdb *IntraBlockState) loadHoistOthers(h *detachHoist, shards int, ph *PrepPhases) ([][]creditedLoad, error) {
	deferred := make([][]creditedLoad, shards)
	others := h.old.others
	sortAddresses(others)
	for _, addr := range others {
		bi := sdb.balanceInc[addr]
		if bi.transferred {
			continue // live by now
		}
		var acc *account.StateAccount
		if _, absent := sdb.nilAccounts[addr]; !absent {
			a, err := sdb.stateReader.ReadAccountData(addr)
			if err != nil {
				return nil, err
			}
			acc = a
		}
		ph.Loaded++
		ph.Pending++
		k := int(addr[0]) * shards / 256
		deferred[k] = append(deferred[k], creditedLoad{addr: addr, acc: acc, bi: bi})
	}
	return deferred, nil
}

// mergePacks packs shard k's account changes: live (in address order) and the
// taken credits that have no object, whose number it returns.
func (h *detachHoist) mergePacks(number uint64, k, shards int, live []changeset.Change) (rows []ChangeSetRow, credited int, err error) {
	border := func(k int) int {
		return sort.Search(len(h.addrs), func(i int) bool { return int(h.addrs[i][0])*shards/256 >= k })
	}
	lo, hi := border(k), border(k+1)
	rows = make([]ChangeSetRow, 0, (hi-lo+len(live))/changeset.PackEntries+1)
	pk := changeset.Packer{Block: number, Emit: func(k, v []byte) error {
		rows = append(rows, ChangeSetRow{K: k, V: v})
		return nil
	}}
	var e []byte
	next := func() error {
		e = changeset.AppendEntry(e[:0], live[0].Key, live[0].Value)
		live = live[1:]
		return pk.Entry(e)
	}
	for i := lo; i < hi; i++ {
		bi := h.old.taken[i]
		if bi == nil {
			continue
		}
		if bi.transferred { // live by now
			h.old.taken[i] = nil
			continue
		}
		for len(live) > 0 && bytes.Compare(live[0].Key, h.addrs[i][:]) < 0 {
			if err := next(); err != nil {
				return nil, 0, err
			}
		}
		if err := pk.Entry(h.old.entry(i)); err != nil {
			return nil, 0, err
		}
		bi.transferred = true // as creditedObject leaves it
		credited++
	}
	for len(live) > 0 {
		if err := next(); err != nil {
			return nil, 0, err
		}
	}
	err = pk.Flush() // adds to rows
	return rows, credited, err
}

// appendCalls appends the credits' account writes, as the shards' logs would hold
// them: the old value from the entry, the new one from the root's account.
func (h *detachHoist) appendCalls(l *StateWriteLog) error {
	for i, bi := range h.old.taken {
		if bi == nil {
			continue
		}
		_, enc, _, err := changeset.SplitEntry(h.old.entry(i))
		if err != nil {
			return err
		}
		original := &account.StateAccount{}
		if len(enc) > 0 {
			if err := original.DecodeForStorageV2(enc); err != nil {
				return err
			}
			original.Initialised = true
		}
		l.addAccount(opUpdateAccount, h.addrs[i], original, &h.base[i])
	}
	return nil
}

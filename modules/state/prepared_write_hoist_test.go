// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/common/length"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/params"
)

const hoistTestBlock = 1000

// Accounts of newHoistFixture that the block credits after its last finalize
// (lateCredits), and one whose credit changes nothing.
var (
	lateHeld       = types.Address{0x11, 0xab} // cached, a credit of 6
	lateHeldZero   = types.Address{0x92, 0xab} // cached, a credit of zero
	lateAbsent     = types.Address{0x53, 0xab} // cached as absent, a credit of 7
	lateAbsentZero = types.Address{0xd4, 0xab} // cached as absent, a credit of zero
	fullAccount    = types.Address{0x75, 0xab} // the largest balance, credited in the fold
)

// newHoistFixture adds to f the accounts whose credits the hoist leaves over.
func newHoistFixture(f *bulkFixture) *bulkFixture {
	// Accounts read from a store are initialised, and only those have an old
	// value; a few stay as they are, to keep the other case in.
	for _, m := range []map[types.Address]*account.StateAccount{f.store, f.known, f.seed} {
		for a, acc := range m {
			if acc != nil && a[len(a)-1]%11 != 0 {
				acc.Initialised = true
			}
		}
	}
	for _, a := range []types.Address{lateHeld, lateHeldZero, fullAccount} {
		acc := account.NewAccount()
		acc.Initialised = true
		acc.Nonce = 3
		acc.Balance.SetUint64(1000)
		if a == fullAccount {
			acc.Balance.SetAllOne()
		}
		f.store[a], f.known[a] = &acc, &acc
	}
	f.known[lateAbsent], f.known[lateAbsentZero] = nil, nil
	f.entries = append(f.entries, AccountApply{Addr: fullAccount, Delta: uint256.NewInt(5)})
	return f
}

// lateCredits is what a block credits without a finalize after it.
func lateCredits(s *IntraBlockState) {
	s.AddBalance(lateHeld, uint256.NewInt(6))
	s.AddBalance(lateHeldZero, new(uint256.Int))
	s.AddBalance(lateAbsent, uint256.NewInt(7))
	s.AddBalance(lateAbsentZero, new(uint256.Int))
}

// hoistWrite is what one prepared write of the fixture's block puts: by its rows,
// and by its calls when the store refuses the rows.
type hoistWrite struct {
	Fast          bool
	Rows          []stateRow
	Acct, Stor    []ChangeSetRow
	Accts, Slots  int
	Creates       int
	Slow          map[string]string // the tables after a store refused the rows
	SlowAccts     int
	usedHoist     bool
	pendingAtPrep int
	taken         int
	others        [2]int // pending ones of the hoist's others: of zero, not of zero
	olds          [3]int // taken entries: no old value, one without code, one of a contract
}

type hoistWriteOpts struct {
	markLive, fromHoist bool
	shards              int
	hoisted             func(h *detachHoist)                   // after the hoist is done, before the root
	atPrep              func(t *testing.T, s *IntraBlockState) // before the prepared write
}

// runHoistWrite runs the fixture's block to its root and prepares its write.
func runHoistWrite(t *testing.T, f *bulkFixture, o hoistWriteOpts) (w hoistWrite) {
	t.Helper()
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	defer func() { kv.ChaindataTablesCfg = prevTables }()
	for _, restore := range []func(){
		SetFinalizeFastForTest(true), SetFinalizeHoistForTest(true), SetPrepDeferLoadsForTest(true),
		SetHistoryIndexDeferredForTest(true), changeset.SetPackedForTest(true),
		SetPrepMarkLiveForTest(o.markLive), SetPrepFromHoistForTest(o.fromHoist),
	} {
		defer restore()
	}
	skipped := modules.PlainAccountWriteSkipped()
	modules.SetPlainAccountWriteSkipped(true)
	defer modules.SetPlainAccountWriteSkipped(skipped)

	njHooks.beforeFold = func(s *IntraBlockState) { s.PrepareDetachHoist() }
	njHooks.afterFold = func(s *IntraBlockState) {
		s.ArmDetachHoist()
		if h := s.hoist; h != nil && o.hoisted != nil {
			<-h.done
			o.hoisted(h)
		}
	}
	njHooks.beforeRoot = lateCredits
	njHooks.afterRoot = func(s *IntraBlockState) {
		if !s.LastRootPrepPhases().Hoisted {
			t.Fatal("the root didn't use the hoist")
		}
		if o.atPrep != nil {
			o.atPrep(t, s)
		}
		w.pendingAtPrep = len(s.pendingIncreaseAddrs())
		if h := s.hoistOld; h != nil {
			for i, bi := range h.old.taken {
				if bi == nil || bi.transferred {
					continue
				}
				switch n := len(h.old.entry(i)); {
				case n <= length.Addr+1:
					w.olds[0]++
				case n <= length.Addr+length.Hash:
					w.olds[1]++
				default:
					w.olds[2]++
				}
			}
			for _, a := range h.old.others {
				if bi := s.balanceInc[a]; !bi.transferred && bi.increase.IsZero() {
					w.others[0]++
				} else if !bi.transferred {
					w.others[1]++
				}
			}
		}
		used, _ := PrepFromHoistStats()
		p, err := PrepareStateWriteShards(s, &params.Rules{IsSpuriousDragon: true}, hoistTestBlock, o.shards)
		if err != nil {
			t.Fatal(err)
		}
		now, _ := PrepFromHoistStats()
		w.usedHoist = now > used
		w.Fast, w.Rows, w.Acct, w.Stor = p.fast, p.rows.rows, p.acct, p.stor
		w.Accts, w.Slots = p.nAccts, p.nSlots

		w.taken = p.phases.Taken

		// The same write where the store holds a slot of a created address.
		creates := p.creates
		if p.log != nil {
			creates = p.log.creates
		}
		if w.Creates = len(creates); w.Creates == 0 {
			t.Fatal("the block creates no address")
		}
		_, tx := memdb.NewTestTx(t)
		if err := tx.Put(modules.Storage, append(creates[0].Bytes(), make([]byte, 32)...), []byte{1}); err != nil {
			t.Fatal(err)
		}
		pw := NewPlainStateWriter(tx, tx, hoistTestBlock)
		if err := p.WriteState(tx, pw); err != nil {
			t.Fatal(err)
		}
		if p.Fast() {
			t.Fatal("the store holds a slot of a created address, and the rows were used")
		}
		if err := p.WriteChangeSets(tx, pw); err != nil {
			t.Fatal(err)
		}
		w.SlowAccts, _ = p.ChangedCounts(pw)
		w.Slow = lazyLogTables(t, tx)
	}
	defer func() {
		njHooks.beforeFold, njHooks.afterFold, njHooks.beforeRoot, njHooks.afterRoot = nil, nil, nil, nil
	}()
	runNJBlock(t, f, true, true, 16)
	return w
}

func sameHoistWrite(a, b hoistWrite) bool {
	for _, w := range []*hoistWrite{&a, &b} {
		w.usedHoist, w.pendingAtPrep, w.taken, w.others, w.olds = false, 0, 0, [2]int{}, [3]int{}
	}
	return reflect.DeepEqual(a, b)
}

// TestShortPrepMatches: with either switch the prepared write has the rows, the
// pack borders and the counts it has without, and the same tables when the store
// refuses the rows. The fixture has credits of absent accounts, of accounts no
// cache holds, of zero, one that changes nothing, late ones that are still
// pending at the write, ones loaded and created over after the fold, and removed
// accounts.
func TestShortPrepMatches(t *testing.T) {
	for name, f := range map[string]*bulkFixture{
		"bulk": newHoistFixture(newBulkFixture(20000)), "random": newHoistFixture(newRandomShardFixture(8, 20000, 0)),
	} {
		for _, shards := range []int{2, 8, 13, 16} {
			want := runHoistWrite(t, f, hoistWriteOpts{shards: shards})
			if want.usedHoist || !want.Fast || len(want.Acct) < 2*shards || want.Creates == 0 || want.pendingAtPrep < detachMinPending {
				t.Fatalf("%s/%d: the old way: hoist %v fast %v packs %d creates %d pending %d", name, shards,
					want.usedHoist, want.Fast, len(want.Acct), want.Creates, want.pendingAtPrep)
			}
			for _, o := range []hoistWriteOpts{{markLive: true}, {fromHoist: true}, {markLive: true, fromHoist: true}} {
				o.shards = shards
				got := runHoistWrite(t, f, o)
				if got.usedHoist != o.fromHoist {
					t.Fatalf("%s/%d %+v: used the hoist: %v", name, shards, o, got.usedHoist)
				}
				if o.fromHoist && (got.others[0] < 2 || got.others[1] < 3 || got.taken < detachMinPending) {
					t.Fatalf("%s/%d: %d taken, left over and pending: %d of zero, %d others", name, shards, got.taken, got.others[0], got.others[1])
				}
				t.Logf("%s/%d %+v: taken without an old value %d, with one %d, of contracts %d", name, shards, o, got.olds[0], got.olds[1], got.olds[2])
				// Empty old values are the same on both ways, so most must not be empty.
				if o.fromHoist && (got.olds[1] < detachMinPending || got.olds[0] == 0 || (name == "bulk" && got.olds[2] == 0)) {
					t.Fatalf("%s/%d: the fixture's old values: %v", name, shards, got.olds)
				}
				if !sameHoistWrite(want, got) {
					t.Fatalf("%s/%d mark %v hoist %v: the write differs: packs %d/%d accounts %d/%d refused %d/%d", name, shards,
						o.markLive, o.fromHoist, len(want.Acct), len(got.Acct), want.Accts, got.Accts, want.SlowAccts, got.SlowAccts)
				}
			}
		}
	}
}

// firstHoist is the first credit of h for which ok holds.
func firstHoist(t *testing.T, h *detachHoist, what string, ok func(i int) bool) int {
	t.Helper()
	for i := range h.addrs {
		if ok(i) {
			return i
		}
	}
	t.Fatalf("no credit in the fixture: %s", what)
	return 0
}

// forgetOther takes a out of what the hoist left over.
func forgetOther(t *testing.T, s *IntraBlockState, a types.Address) {
	t.Helper()
	o := &s.hoistOld.old
	i := slices.Index(o.others, a)
	if i < 0 || s.balanceInc[a].transferred {
		t.Fatalf("%x isn't a pending credit that the hoist left over", a)
	}
	o.others = slices.Delete(o.others, i, i+1)
}

// TestShortPrepControls: each fault put in on purpose changes the write.
func TestShortPrepControls(t *testing.T) {
	f := newHoistFixture(newBulkFixture(20000))
	want := runHoistWrite(t, f, hoistWriteOpts{shards: 8})
	taken := func(h *detachHoist, i int) bool { return h.old.taken[i] != nil && !h.old.taken[i].transferred }
	for name, o := range map[string]hoistWriteOpts{
		"none": {},
		"old values encoded after the normalising": {hoisted: func(h *detachHoist) {
			h.old.init(len(h.addrs), h.old.per)
			for i, a := range h.addrs {
				h.old.add(i, a, &h.base[i], h.has[i])
			}
		}},
		"a credit left out": {atPrep: func(t *testing.T, s *IntraBlockState) {
			h := s.hoistOld
			h.old.taken[firstHoist(t, h, "taken", func(i int) bool { return taken(h, i) })] = nil
		}},
		"a credit that changes nothing written": {atPrep: func(t *testing.T, s *IntraBlockState) {
			h := s.hoistOld
			i := firstHoist(t, h, "full account", func(i int) bool { return h.addrs[i] == fullAccount })
			if !h.has[i] || h.old.taken[i] != nil {
				t.Fatal("the full account's credit was taken, or its account not found")
			}
			forgetOther(t, s, fullAccount)
			h.old.taken[i] = s.balanceInc[fullAccount]
		}},
		"a late credit forgotten":                      {atPrep: func(t *testing.T, s *IntraBlockState) { forgetOther(t, s, lateHeld) }},
		"a late credit of an absent account forgotten": {atPrep: func(t *testing.T, s *IntraBlockState) { forgetOther(t, s, lateAbsent) }},
		"another old value": {atPrep: func(t *testing.T, s *IntraBlockState) {
			h := s.hoistOld
			i := firstHoist(t, h, "old value", func(i int) bool { return taken(h, i) && len(h.old.entry(i)) > length.Addr+1 })
			e := h.old.entry(i)
			e[len(e)-1] ^= 1
		}},
	} {
		t.Run(name, func(t *testing.T) {
			o.shards, o.fromHoist = 8, true
			got := runHoistWrite(t, f, o)
			if !got.usedHoist {
				t.Fatal("the hoist's entries weren't used")
			}
			if same := sameHoistWrite(want, got); same != (name == "none") {
				t.Fatalf("the write is the same: %v", same)
			}
		})
	}
}

// TestShortPrepMarkControl: a live account that is missing in the dirty set loses
// its row, and markLiveFoldPending puts exactly the live marked credits in.
func TestShortPrepMarkControl(t *testing.T) {
	f := newHoistFixture(newBulkFixture(20000))
	want := runHoistWrite(t, f, hoistWriteOpts{shards: 8, markLive: true})
	drop := func(s *IntraBlockState) (types.Address, bool) {
		for i, bi := range s.foldBIs {
			a := s.foldCredits[i]
			if obj := s.stateObjects[a]; bi.fold && obj != nil && !obj.empty() && !accountsEqual(&obj.original, &obj.data) {
				return a, true
			}
		}
		return types.Address{}, false
	}
	seen := false
	remark := hoistWriteOpts{shards: 8, markLive: true, atPrep: func(_ *testing.T, s *IntraBlockState) {
		a, ok := drop(s)
		if seen = ok; !ok {
			return
		}
		delete(s.stateObjectsDirty, a)
		delete(s.journal.dirties, a)
	}}
	if got := runHoistWrite(t, f, remark); !seen || !sameHoistWrite(want, got) {
		t.Fatalf("live marked credit found %v; it wasn't put back into the dirty set", seen)
	}
	unmark := remark
	unmark.atPrep = func(_ *testing.T, s *IntraBlockState) {
		a, _ := drop(s)
		delete(s.stateObjectsDirty, a)
		delete(s.journal.dirties, a)
		s.balanceInc[a].fold = false
	}
	if sameHoistWrite(want, runHoistWrite(t, f, unmark)) {
		t.Fatal("a live account outside the dirty set kept its row")
	}
}

// TestShortPrepOldWay: a credit the root hasn't seen sends the block the old way.
func TestShortPrepOldWay(t *testing.T) {
	f := newHoistFixture(newBulkFixture(20000))
	late := func(_ *testing.T, s *IntraBlockState) {
		bi := &BalanceIncrease{count: 1}
		bi.increase.SetUint64(9)
		s.balanceInc[untrackedCredit] = bi
	}
	want := runHoistWrite(t, f, hoistWriteOpts{shards: 8, atPrep: late})
	got := runHoistWrite(t, f, hoistWriteOpts{shards: 8, atPrep: late, fromHoist: true})
	if got.usedHoist || !sameHoistWrite(want, got) {
		t.Fatalf("used the hoist: %v", got.usedHoist)
	}
}

// BenchmarkShortPrep times the prepared write of one block of n accounts.
func BenchmarkShortPrep(b *testing.B) {
	for _, o := range []hoistWriteOpts{{}, {markLive: true}, {fromHoist: true}} {
		b.Run(fmt.Sprintf("mark=%v/hoist=%v", o.markLive, o.fromHoist), func(b *testing.B) {
			benchmarkShortPrep(b, o)
		})
	}
}

// benchmarkShortPrep: a line G block, 8,000 senders and 278,000 credited accounts
// that a cache holds, and the removal of the system address. The state is built
// and its root taken outside the timer; hoist-ms is the hoist's own time there,
// into which the switch moves the encoding of the old values.
func benchmarkShortPrep(b *testing.B, o hoistWriteOpts) {
	const senders, credits = 8000, 278000
	known := bulkKnown{}
	entries := make([]AccountApply, 0, senders+credits)
	for i := range senders + credits {
		domain := byte(1)
		if i >= senders {
			domain = 2
		}
		a := benchAddr(domain, i)
		acc := account.NewAccount()
		acc.Initialised = true
		acc.Balance.SetUint64(uint64(1e18) + uint64(i))
		acc.Nonce = uint64(i % 300)
		known[a] = &acc
		e := AccountApply{Addr: a}
		if i < senders {
			e.Balance.SetUint64(uint64(9e17) + uint64(i))
			e.Nonce = acc.Nonce + 40
		} else {
			e.Delta = uint256.NewInt(uint64(1000 + i))
		}
		entries = append(entries, e)
	}
	for _, restore := range []func(){
		SetFinalizeFastForTest(true), SetFinalizeHoistForTest(true), SetPrepDeferLoadsForTest(true),
		SetPrepLoadParForTest(8), SetHistoryIndexDeferredForTest(true), changeset.SetPackedForTest(true),
		SetPrepMarkLiveForTest(o.markLive), SetPrepFromHoistForTest(o.fromHoist),
	} {
		defer restore()
	}
	skipped := modules.PlainAccountWriteSkipped()
	modules.SetPlainAccountWriteSkipped(true)
	defer modules.SetPlainAccountWriteSkipped(skipped)
	rules := &params.Rules{IsSpuriousDragon: true}
	var ph PrepPhases
	var hoist time.Duration
	for range b.N {
		b.StopTimer()
		pf := NewAccountPrefetch(noStore{})
		pf.SetKnown(known)
		s := New(pf)
		s.SetAccountPrefetch(pf)
		s.SetDetachedPendingCredits(true)
		s.SetFoldNoJournal(true)
		s.PrepareDetachHoist()
		s.ApplyAccountsSharded(entries, 16)
		s.SetFoldNoJournal(false)
		s.ArmDetachHoist()
		s.AddBalance(SystemAddress, new(uint256.Int))
		s.GetBalance(SystemAddress)
		if err := s.FinalizeTx(rules, NewNoopWriter()); err != nil {
			b.Fatal(err)
		}
		s.SetRootComputer(&capturingRootComputer{})
		s.IntermediateRoot()
		if !s.LastRootPrepPhases().Hoisted {
			b.Fatal("the root didn't use the hoist")
		}
		hoist += s.LastRootPrepPhases().HoistRun
		runtime.GC() // not in the timed part
		b.StartTimer()
		p, err := PrepareStateWriteShards(s, rules, hoistTestBlock, 8)
		if err != nil {
			b.Fatal(err)
		}
		q := p.Phases()
		if !p.fast || p.nAccts != senders+credits || q.Taken != map[bool]int{true: credits}[o.fromHoist] {
			b.Fatalf("fast %v, %d accounts, %d taken from the hoist", p.fast, p.nAccts, q.Taken)
		}
		ph.Load += q.Load
		ph.Mark += q.Mark
		ph.Commit += q.Commit
		ph.Encode += q.Encode
		ph.Tail += q.Tail
	}
	ms := func(d time.Duration) float64 { return d.Seconds() * 1e3 / float64(b.N) }
	b.ReportMetric(ms(ph.Load), "load-ms")
	b.ReportMetric(ms(ph.Mark), "mark-ms")
	b.ReportMetric(ms(ph.Commit), "commit-ms")
	b.ReportMetric(ms(ph.Encode), "encode-ms")
	b.ReportMetric(ms(ph.Tail), "tail-ms")
	b.ReportMetric(ms(hoist), "hoist-ms")
}

// noStore is a store without accounts: the benchmark's are all in the cache.
type noStore struct{ StateReader }

func (noStore) ReadAccountData(types.Address) (*account.StateAccount, error) { return nil, nil }

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/params"
)

const hoistTestBlock = 1000

// hoistWrite is what one prepared write of the fixture's block puts, by its rows
// and by its calls replayed.
type hoistWrite struct {
	Fast          bool
	Rows          []stateRow
	Acct, Stor    []ChangeSetRow
	Accts, Slots  int
	Creates       int
	LogAcct       []ChangeSetRow
	LogStor       []ChangeSetRow
	LogAccts      int
	usedHoist     bool
	pendingAtPrep int
}

type hoistWriteOpts struct {
	markLive, fromHoist bool
	shards              int
	hoisted             func(h *detachHoist)     // after the hoist is done, before the root
	atPrep              func(s *IntraBlockState) // before the prepared write
}

// runHoistWrite runs the fixture's block to its root and prepares its write.
func runHoistWrite(t *testing.T, f *bulkFixture, o hoistWriteOpts) (w hoistWrite) {
	t.Helper()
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
	njHooks.afterRoot = func(s *IntraBlockState) {
		if !s.LastRootPrepPhases().Hoisted {
			t.Fatal("the root didn't use the hoist")
		}
		if o.atPrep != nil {
			o.atPrep(s)
		}
		w.pendingAtPrep = len(s.pendingIncreaseAddrs())
		used, _ := PrepFromHoistStats()
		p, err := PrepareStateWriteShards(s, &params.Rules{IsSpuriousDragon: true}, hoistTestBlock, o.shards)
		if err != nil {
			t.Fatal(err)
		}
		now, _ := PrepFromHoistStats()
		w.usedHoist = now > used
		w.Fast, w.Rows, w.Acct, w.Stor = p.fast, p.rows.rows, p.acct, p.stor
		w.Accts, w.Slots = p.nAccts, p.nSlots

		// The calls, as WriteState replays them when it refuses the rows.
		log := p.log
		if log == nil {
			if p.shardLogs == nil {
				t.Fatal("the block creates no address: its calls aren't kept")
			}
			log = mergeShardLogs(p.shardLogs)
			if p.hoisted != nil {
				if err := p.hoisted.appendCalls(log); err != nil {
					t.Fatal(err)
				}
			}
		}
		w.Creates = len(log.creates)
		var rows stateRows
		pw := &PlainStateWriter{db: &rows, csw: NewChangeSetWriterPlain(nil, hoistTestBlock)}
		if err := log.Replay(pw); err != nil {
			t.Fatal(err)
		}
		if w.LogAcct, w.LogStor, err = pw.csw.EncodeChangeSets(); err != nil {
			t.Fatal(err)
		}
		w.LogAccts, _ = pw.csw.ChangedCounts()
	}
	defer func() { njHooks.beforeFold, njHooks.afterFold, njHooks.afterRoot = nil, nil, nil }()
	runNJBlock(t, f, true, true, 16)
	return w
}

func sameHoistWrite(a, b hoistWrite) bool {
	a.usedHoist, b.usedHoist, a.pendingAtPrep, b.pendingAtPrep = false, false, 0, 0
	return reflect.DeepEqual(a, b)
}

// TestShortPrepMatches: with either switch the prepared write has the rows, the
// pack borders, the counts and the replayed calls it has without. The fixture has
// credits of absent accounts, of accounts no cache holds, of zero, late ones,
// ones loaded and created over after the fold, and removed accounts.
func TestShortPrepMatches(t *testing.T) {
	for name, f := range map[string]*bulkFixture{
		"bulk": newBulkFixture(20000), "random": newRandomShardFixture(8, 20000, 0),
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
				if !sameHoistWrite(want, got) {
					t.Fatalf("%s/%d mark %v hoist %v: the write differs: packs %d/%d accounts %d/%d replayed %d/%d", name, shards,
						o.markLive, o.fromHoist, len(want.Acct), len(got.Acct), want.Accts, got.Accts, want.LogAccts, got.LogAccts)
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

// TestShortPrepControls: each fault put in on purpose changes the write.
func TestShortPrepControls(t *testing.T) {
	f := newBulkFixture(20000)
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
		"a credit left out": {atPrep: func(s *IntraBlockState) {
			h := s.hoistOld
			h.old.taken[firstHoist(t, h, "taken", func(i int) bool { return taken(h, i) })] = nil
		}},
		"a zero credit written": {atPrep: func(s *IntraBlockState) {
			h := s.hoistOld
			i := firstHoist(t, h, "zero", func(i int) bool {
				bi := s.balanceInc[h.addrs[i]]
				return h.has[i] && h.old.taken[i] == nil && bi != nil && !bi.transferred && bi.increase.IsZero()
			})
			h.old.taken[i] = s.balanceInc[h.addrs[i]]
		}},
		"a late credit forgotten": {atPrep: func(s *IntraBlockState) {
			o := &s.hoistOld.old
			for i, a := range o.others {
				if bi := s.balanceInc[a]; !bi.transferred && !bi.increase.IsZero() {
					o.others = append(o.others[:i:i], o.others[i+1:]...)
					return
				}
			}
			t.Fatal("no late credit in the fixture")
		}},
		"the old value of another account": {atPrep: func(s *IntraBlockState) {
			h := s.hoistOld
			i := firstHoist(t, h, "nonce", func(i int) bool { return taken(h, i) && h.base[i].Nonce > 0 })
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
	f := newBulkFixture(20000)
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
	remark := hoistWriteOpts{shards: 8, markLive: true, atPrep: func(s *IntraBlockState) {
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
	unmark.atPrep = func(s *IntraBlockState) {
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
	f := newBulkFixture(20000)
	late := func(s *IntraBlockState) {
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
// that a cache holds. The state is built and its root taken outside the timer.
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
		if err := s.FinalizeTx(rules, NewNoopWriter()); err != nil {
			b.Fatal(err)
		}
		s.SetRootComputer(&capturingRootComputer{})
		s.IntermediateRoot()
		if !s.LastRootPrepPhases().Hoisted {
			b.Fatal("the root didn't use the hoist")
		}
		b.StartTimer()
		p, err := PrepareStateWriteShards(s, rules, hoistTestBlock, 8)
		if err != nil {
			b.Fatal(err)
		}
		if !p.fast || p.nAccts != senders+credits {
			b.Fatalf("fast %v, %d accounts", p.fast, p.nAccts)
		}
		q := p.Phases()
		ph.Load += q.Load
		ph.Mark += q.Mark
		ph.Commit += q.Commit
		ph.Encode += q.Encode
	}
	ms := func(d time.Duration) float64 { return d.Seconds() * 1e3 / float64(b.N) }
	b.ReportMetric(ms(ph.Load), "load-ms")
	b.ReportMetric(ms(ph.Mark), "mark-ms")
	b.ReportMetric(ms(ph.Commit), "commit-ms")
	b.ReportMetric(ms(ph.Encode), "encode-ms")
}

// noStore is a store without accounts: the benchmark's are all in the cache.
type noStore struct{ StateReader }

func (noStore) ReadAccountData(types.Address) (*account.StateAccount, error) { return nil, nil }

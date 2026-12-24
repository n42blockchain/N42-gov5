// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// memBase is the state before a block, its accounts all cached
// (state.KnownAccounts) so that credits detach. A nil account is absent.
type memBase struct {
	accts map[types.Address]*account.StateAccount
	slots map[types.Address]map[types.Hash]*uint256.Int
}

func (m memBase) Peek(a types.Address) (*account.StateAccount, bool) { return m.accts[a], true }
func (m memBase) Get(a types.Address) (*account.StateAccount, bool) {
	acc, _ := m.ReadAccountData(a)
	return acc, true
}
func (m memBase) ReadAccountData(a types.Address) (*account.StateAccount, error) {
	if acc := m.accts[a]; acc != nil {
		c := *acc
		return &c, nil
	}
	return nil, nil
}
func (m memBase) ReadAccountStorage(a types.Address, k *types.Hash) ([]byte, error) {
	if v := m.slots[a][*k]; v != nil && !v.IsZero() {
		return v.Bytes(), nil
	}
	return nil, nil
}
func (memBase) ReadAccountCode(types.Address, types.Hash) ([]byte, error)  { return []byte{1}, nil }
func (memBase) ReadAccountCodeSize(types.Address, types.Hash) (int, error) { return 1, nil }
func (m memBase) ForEachStorage(a types.Address, f func(types.Hash, []byte) bool) error {
	for k, v := range m.slots[a] {
		if !v.IsZero() && !f(k, v.Bytes()) {
			break
		}
	}
	return nil
}

// apply moves the state on by a block's whole dirty set.
func (m memBase) apply(accts map[types.Address]*account.StateAccount, slots map[types.Address]map[types.Hash]*uint256.Int) {
	for a, acc := range accts {
		if acc == nil || state.AccountIsEmpty(acc) {
			delete(m.accts, a)
			delete(m.slots, a)
			continue
		}
		c := *acc
		m.accts[a] = &c
	}
	for a, s := range slots {
		if m.slots[a] == nil {
			m.slots[a] = map[types.Hash]*uint256.Int{}
		}
		for k, v := range s {
			if v == nil || v.IsZero() {
				delete(m.slots[a], k)
			} else {
				m.slots[a][k] = v.Clone()
			}
		}
	}
}

// foldedState is a state with entries folded the way the lanes fold a block
// (no journal, sharded, the detach hoisted).
func foldedState(base memBase, entries []state.AccountApply) *state.IntraBlockState {
	pf := state.NewAccountPrefetch(base)
	pf.SetKnown(base)
	ibs := state.New(pf)
	ibs.SetAccountPrefetch(pf)
	ibs.SetDetachedPendingCredits(true)
	ibs.Reserve(len(entries), len(entries))
	ibs.SetFoldNoJournal(true)
	ibs.PrepareDetachHoist()
	ibs.ApplyAccountsSharded(entries, 16)
	ibs.SetFoldNoJournal(false)
	ibs.ArmDetachHoist()
	return ibs
}

// legSwitches are the switches of the benchmark legs around the root.
func legSwitches() func() {
	var undo []func()
	for _, f := range []func(){
		state.SetFinalizeFastForTest(true), state.SetFinalizeHoistForTest(true), state.SetPrehookCutForTest(1),
		SetRootOpsFromRunForTest("off"), SetRootOpsUnlockedForTest("on"),
	} {
		undo = append(undo, f)
	}
	return func() {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
	}
}

// partsWatch is the QMDB root computer, noting what it is given.
type partsWatch struct {
	*QMDBRootComputer
	parts *state.RootAccounts
	slots map[types.Address]map[types.Hash]*uint256.Int
}

func (p *partsWatch) ComputeRootAccounts(a *state.RootAccounts, s map[types.Address]map[types.Hash]*uint256.Int, hint any) (types.Hash, error) {
	p.parts, p.slots = a, s
	return p.QMDBRootComputer.ComputeRootAccounts(a, s, hint)
}

// TestCreditIndexSameTree runs a chain of blocks twice on two QMDB trees, with
// the credits in the map and in the index: every block's root, undo record,
// operation list and tree label must be the same. The blocks hold transfers,
// credits to absent, live, destroyed and just created accounts, zero credits,
// contracts with storage and code, and accounts that end empty.
func TestCreditIndexSameTree(t *testing.T) {
	defer legSwitches()()
	for _, workers := range []int{0, 16} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			defer SetRootOpsWorkersForTest(workers)()
			testCreditIndexSameTree(t)
		})
	}
}

func testCreditIndexSameTree(t *testing.T) {
	const people, blocks = 12000, 6
	rng := rand.New(rand.NewSource(41))
	addrs := make([]types.Address, people)
	base := memBase{accts: map[types.Address]*account.StateAccount{}, slots: map[types.Address]map[types.Hash]*uint256.Int{}}
	for i := range addrs {
		addrs[i] = randAddr(rng)
		if i%50 < 4 { // many addresses behind one prefix
			copy(addrs[i][:], []byte{0xab, 0xcd})
		}
		if i%3 != 0 {
			acc := account.NewAccount()
			acc.Balance.SetUint64(1e15)
			acc.CodeHash = types.Hash{} // as the root normalises it
			base.accts[addrs[i]] = &acc
		}
	}
	off, on := NewQMDBRootComputer(), &partsWatch{QMDBRootComputer: NewQMDBRootComputer()}
	off.EnableUndoRecording()
	on.EnableUndoRecording()
	rules := &params.Rules{IsSpuriousDragon: true, IsByzantium: true, IsLondon: true}
	_, refused0 := state.CreditIndexStats()
	used, stored, deleted, empty := 0, 0, 0, 0
	for n := 1; n <= blocks; n++ {
		seed := rng.Int63()
		run := func(indexed bool, rc state.RootComputer, tree *QMDBRootComputer) (types.Hash, *state.IntraBlockState) {
			defer state.SetPrehookCreditIndexForTest(indexed)()
			r := rand.New(rand.NewSource(seed))
			perm := r.Perm(people)
			var entries []state.AccountApply
			for i, j := range perm[:9000] {
				e := state.AccountApply{Addr: addrs[j]}
				switch {
				case i < 1500: // a sender
					e.Balance.SetUint64(uint64(1 + r.Intn(1e9)))
					e.Nonce = uint64(n)
				case i < 1520:
					e.Delete = true
				case i < 1540: // written to nothing
				default:
					e.Delta = uint256.NewInt(uint64(r.Intn(6)))
				}
				entries = append(entries, e)
			}
			ibs := foldedState(base, entries)
			// Behind the fold: contracts, a credit that becomes a live object,
			// late credits, one to a destroyed account.
			for i := 0; i < 12; i++ {
				c := randAddr(r)
				ibs.CreateAccount(c, true)
				ibs.SetCode(c, []byte{0x60, byte(i), byte(n)})
				k := types.BytesToHash([]byte{byte(i)})
				ibs.SetState(c, &k, *uint256.NewInt(uint64(i)))
				ibs.AddBalance(c, uint256.NewInt(7))
				addr := addrs[perm[2000+i]]
				ibs.GetBalance(addr)
				ibs.AddBalance(addrs[perm[2100+i]], uint256.NewInt(3))
				ibs.AddBalance(addrs[perm[9500+i]], uint256.NewInt(uint64(i%2)))
				ibs.Selfdestruct(addrs[perm[2200+i]])
			}
			if err := ibs.FinalizeTx(rules, state.NewNoopWriter()); err != nil {
				t.Fatal(err)
			}
			ibs.AddBalance(addrs[perm[2200]], uint256.NewInt(5))
			ibs.AddBalance(randAddr(r), new(uint256.Int)) // ends empty, never loaded
			h := NewAccountOpsHint()
			h.MarkBuilt()
			ibs.SetRootOpsHint(h)
			ibs.SetRootComputer(rc)
			ibs.SetRootPostStateHook(func(p *state.PostState) {
				tree.LabelNextRoot(p, uint64(n), types.Hash{byte(n)}, types.Hash{byte(n - 1)})
			})
			root := ibs.IntermediateRoot()
			if a := tree.AppliedState(); !a.Labelled || a.Number != uint64(n) {
				t.Fatalf("block %d indexed=%v: the root has no label: %+v", n, indexed, a)
			}
			return root, ibs
		}
		wantRoot, want := run(false, off, off)
		gotRoot, got := run(true, on, on.QMDBRootComputer)
		if gotRoot != wantRoot {
			t.Fatalf("block %d: root %x, want %x", n, gotRoot, wantRoot)
		}
		if !bytes.Equal(off.LastUndo().Marshal(), on.LastUndo().Marshal()) {
			t.Fatalf("block %d: the undo record differs", n)
		}
		wantSet, wantSlots := want.LastRootDirtySet()
		gotSet, _ := got.LastRootDirtySet()
		if len(gotSet) != len(wantSet) {
			t.Fatalf("block %d: %d accounts, want %d", n, len(gotSet), len(wantSet))
		}
		live, credits := on.parts.Parts()
		if got.LastRootPrepPhases().Credits != credits.Len() || credits.Len() < 2048 || !got.LastRootPrepPhases().Hoisted {
			t.Fatalf("block %d: %d credits in the index", n, credits.Len())
		}
		used++
		wantOps := buildRootOpsToday(wantSet, nil, wantSlots)
		for _, w := range []int{0, 2, 3, 16, 64} {
			restore := SetRootOpsWorkersForTest(w)
			d := diffOps(wantOps, buildRootOpsToday(live, credits, on.slots))
			restore()
			if d != "" {
				t.Fatalf("block %d, %d workers: %s", n, w, d)
			}
		}
		// The hint of the run (N42_ROOT_OPS_FROM_RUN) with most accounts.
		restore := SetRootOpsFromRunForTest("on")
		h := NewAccountOpsHint()
		var finals []HintAccount
		for a, acc := range wantSet {
			if acc != nil && a[19]%5 != 0 {
				finals = append(finals, HintAccount{Addr: a, Acct: *acc})
			}
		}
		h.Build(finals)
		ops, st := buildRootOps(live, credits, on.slots, h)
		restore()
		if d := diffOps(wantOps, ops); d != "" || st.hits != len(finals) {
			t.Fatalf("block %d with a hint: %s, %+v", n, d, st)
		}
		for a, acc := range wantSet {
			if acc == nil {
				deleted++
			} else if state.AccountIsEmpty(acc) {
				if _, ok := live[a]; !ok {
					empty++
				}
			}
		}
		stored += len(wantSlots)
		base.apply(wantSet, wantSlots)
	}
	if _, refused := state.CreditIndexStats(); refused != refused0 || stored == 0 || deleted == 0 || empty == 0 {
		t.Fatalf("refused %d, storage %d, deleted %d, empty credits %d", refused-refused0, stored, deleted, empty)
	}
	t.Logf("%d blocks on the index, %d accounts with storage, %d deleted, %d credits that end empty", used, stored, deleted, empty)
}

// BenchmarkCreditIndex times a block of the line G allocation (N42_BENCH_ALLOC)
// with the credits in the map and in the index, in the legs' configuration: the
// root's part before the post-state hook, the ops, the apply, and then the
// child's reads of all of the block's accounts through its post-state on eight
// goroutines. The wait for the hoisted look-ups is left out of every figure.
//
//	N42_BENCH_ALLOC=/data/n42-build/perf/line-g/alloc-line-g.json go test \
//	  -tags nosqlite,noboltdb -run NONE -bench BenchmarkCreditIndex -benchtime 20x -cpu 8,16 ./modules/state/commitment/
func BenchmarkCreditIndex(b *testing.B) {
	path := os.Getenv("N42_BENCH_ALLOC")
	if path == "" {
		b.Skip("N42_BENCH_ALLOC names the allocation")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	var alloc map[string]struct{ Balance string }
	if err := json.Unmarshal(raw, &alloc); err != nil {
		b.Fatal(err)
	}
	base := memBase{accts: make(map[types.Address]*account.StateAccount, len(alloc))}
	var all []types.Address
	sender := map[types.Address]bool{}
	for s, v := range alloc {
		a := types.HexToAddress(s)
		acc := account.NewAccount()
		acc.Balance.SetUint64(1e18)
		base.accts[a] = &acc
		sender[a] = v.Balance != "0x1"
		all = append(all, a)
	}
	sort.Slice(all, func(i, j int) bool { return bytes.Compare(all[i][:], all[j][:]) < 0 })
	order := rand.New(rand.NewSource(3)).Perm(len(all))
	for _, indexed := range []bool{false, true} {
		b.Run(fmt.Sprintf("index=%v", indexed), func(b *testing.B) {
			defer legSwitches()()
			defer SetRootOpsWorkersForTest(16)()
			defer state.SetPrehookCreditIndexForTest(indexed)()
			prevW := qmdb.ShardApplyWorkers
			qmdb.ShardApplyWorkers = 16
			defer func() { qmdb.ShardApplyWorkers = prevW }()
			rc := NewQMDBRootComputer()
			rc.t.SetIndex(qmdb.NewIndexFor(rc.t, 1<<20))
			rc.t.SetCold(noColdRows{})
			lag := &qmdb.EvictLag{K: 3}
			if _, err := rc.ComputeRoot(base.accts, nil); err != nil {
				b.Fatal(err)
			}
			var pre, detach, idx, ops, apply, root, read time.Duration
			credits := 0
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				entries := make([]state.AccountApply, 0, len(all))
				for _, j := range order {
					e := state.AccountApply{Addr: all[j]}
					if sender[all[j]] {
						e.Balance.SetUint64(1e18 - uint64(i+1)*1e12)
						e.Nonce = uint64(41 * (i + 1))
					} else {
						e.Delta = uint256.NewInt(uint64(i + 1))
					}
					entries = append(entries, e)
				}
				ibs := foldedState(base, entries)
				ibs.SetRootComputer(rc)
				h := NewAccountOpsHint()
				h.MarkBuilt()
				ibs.SetRootOpsHint(h)
				var post *state.PostState
				ibs.SetRootPostStateHook(func(p *state.PostState) { post = p })
				time.Sleep(120 * time.Millisecond) // the hoist runs beside the block's end
				b.StartTimer()
				t0 := time.Now()
				ibs.IntermediateRoot()
				took := time.Since(t0)
				b.StopTimer()
				rp, cr := ibs.LastRootPrepPhases(), LastComputeRootPhases()
				credits = rp.Credits
				root += took - rp.HoistWait
				pre += rp.Pending + rp.Detach + rp.Mat + rp.Merge + rp.Sort + rp.Loop + rp.Tail - rp.HoistWait
				detach += rp.Detach - rp.HoistWait
				idx += rp.CredIndex
				ops += cr.PreOps + cr.Collect
				apply += cr.Apply
				// The child's reads, in the order of its own transfers.
				reader := state.NewPostStateReader(post, memBase{})
				const readers = 8
				var wg sync.WaitGroup
				t0 = time.Now()
				for w := 0; w < readers; w++ {
					wg.Add(1)
					go func(w int) {
						defer wg.Done()
						for k := w; k < len(order); k += readers {
							if acc, err := reader.ReadAccountData(all[order[k]]); err != nil || acc == nil {
								b.Error("an account of the block is absent")
								return
							}
						}
					}(w)
				}
				wg.Wait()
				read += time.Since(t0)
				lag.Evict(rc.t, rc.t.NextSlot(), rc.t.NextSlot())
			}
			ms := func(d time.Duration) float64 { return float64(d.Nanoseconds()) / float64(b.N) / 1e6 }
			b.ReportMetric(float64(credits), "indexed")
			b.ReportMetric(ms(pre), "prehook-ms")
			b.ReportMetric(ms(detach), "detach-ms")
			b.ReportMetric(ms(idx), "index-ms")
			b.ReportMetric(ms(ops), "ops-ms")
			b.ReportMetric(ms(apply), "apply-ms")
			b.ReportMetric(ms(root), "root-ms")
			b.ReportMetric(ms(read), "childreads-ms")
			b.ReportMetric(ms(read)*1e6*8/float64(len(all)), "ns/read")
		})
	}
}

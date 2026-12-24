// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"bytes"
	"fmt"
	"sort"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// mapOnlyRootComputer is a root computer that doesn't take the parts of a set.
type mapOnlyRootComputer struct{ c *capturingRootComputer }

func (m mapOnlyRootComputer) ComputeRoot(a map[types.Address]*account.StateAccount, s map[types.Address]map[types.Hash]*uint256.Int) (types.Hash, error) {
	return m.c.ComputeRoot(a, s)
}

// mapOnlyRootForTest makes the block builders of these tests use one.
var mapOnlyRootForTest bool

func testRootComputer(c *capturingRootComputer) RootComputer {
	if mapOnlyRootForTest {
		return mapOnlyRootComputer{c}
	}
	return c
}

// markedBase is a store whose every answer says that it came from the store:
// a post-state that lets a read of its own through gives itself away.
type markedBase struct{}

func (markedBase) ReadAccountData(a types.Address) (*account.StateAccount, error) {
	acc := account.NewAccount()
	acc.Nonce = 777_000 + uint64(a[19])
	acc.Balance.SetUint64(888_000)
	return &acc, nil
}

func (markedBase) ReadAccountStorage(a types.Address, k *types.Hash) ([]byte, error) {
	return []byte{0x99, a[19], k[31]}, nil
}

func (markedBase) ReadAccountCode(a types.Address, _ types.Hash) ([]byte, error) {
	return []byte{0x98, a[19]}, nil
}
func (markedBase) ReadAccountCodeSize(types.Address, types.Hash) (int, error) { return 98, nil }
func (markedBase) ForEachStorage(_ types.Address, f func(types.Hash, []byte) bool) error {
	for i := byte(1); i < 9; i++ {
		if !f(types.BytesToHash([]byte{i}), []byte{0x97, i}) {
			break
		}
	}
	return nil
}

// requireSameReads asks both post-states every question a child can ask, for
// each account of the block, the addresses beside it, and some it never saw.
func requireSameReads(t *testing.T, tag string, want, got *PostState) (asked int) {
	t.Helper()
	w, g := NewPostStateReader(want, markedBase{}), NewPostStateReader(got, markedBase{})
	addrs := map[types.Address]struct{}{SystemAddress: {}, {}: {}, {0xff, 0xff}: {}}
	for _, ps := range []*PostState{want, got} {
		for a := range ps.accts.Map() {
			addrs[a] = struct{}{}
			for _, d := range []int{-1, 1} {
				if b, ok := neighbourAddress(a, d); ok {
					addrs[b] = struct{}{}
				}
			}
		}
	}
	each := func(r *PostStateReader, a types.Address) string {
		var s []string
		if err := r.ForEachStorage(a, func(k types.Hash, v []byte) bool {
			s = append(s, fmt.Sprintf("%x=%x", k, v))
			return true
		}); err != nil {
			t.Fatal(err)
		}
		sort.Strings(s)
		return fmt.Sprint(s)
	}
	for a := range addrs {
		wa, werr := w.ReadAccountData(a)
		ga, gerr := g.ReadAccountData(a)
		if werr != nil || gerr != nil {
			t.Fatal(werr, gerr)
		}
		if (wa == nil) != (ga == nil) || (wa != nil && *wa != *ga) {
			t.Fatalf("%s: account %x reads %+v, want %+v", tag, a, ga, wa)
		}
		wo, wok := want.AccountOf(a)
		go_, gok := got.AccountOf(a)
		if wok != gok || (wo == nil) != (go_ == nil) || (wo != nil && *wo != *go_) {
			t.Fatalf("%s: AccountOf %x is %+v %v, want %+v %v", tag, a, go_, gok, wo, wok)
		}
		for i := byte(0); i < 8; i++ {
			k := types.BytesToHash([]byte{i})
			wv, _ := w.ReadAccountStorage(a, &k)
			gv, _ := g.ReadAccountStorage(a, &k)
			if !bytes.Equal(wv, gv) {
				t.Fatalf("%s: slot %x/%d reads %x, want %x", tag, a, i, gv, wv)
			}
		}
		if x, y := each(w, a), each(g, a); x != y {
			t.Fatalf("%s: the slots of %x are %s, want %s", tag, a, y, x)
		}
		if wa != nil {
			wc, _ := w.ReadAccountCode(a, wa.CodeHash)
			gc, _ := g.ReadAccountCode(a, wa.CodeHash)
			wn, _ := w.ReadAccountCodeSize(a, wa.CodeHash)
			gn, _ := g.ReadAccountCodeSize(a, wa.CodeHash)
			if !bytes.Equal(wc, gc) || wn != gn {
				t.Fatalf("%s: the code of %x differs", tag, a)
			}
		}
	}
	if want.Accounts() != got.Accounts() {
		t.Fatalf("%s: %d accounts, want %d", tag, got.Accounts(), want.Accounts())
	}
	return len(addrs)
}

// keptInIndex is the index of a post-state, nil for none.
func keptInIndex(ps *PostState) *CreditIndex {
	_, credits := ps.accts.Parts()
	return credits
}

// N42_PREHOOK_CREDIT_INDEX leaves everything a block leaves as it was on the
// balance-credit edge cases (runPrehookEdgeBlock: tiny and zero credits, late
// ones, credits to absent, loaded, destroyed and reverted accounts), and the
// post-state with the index answers every read as the map does. That holds for
// each N42_PREHOOK_CUT, and for a root computer that needs the map.
func TestCreditIndexMatchesMap(t *testing.T) {
	defer SetFinalizeFastForTest(true)()
	for _, sh := range []struct{ senders, recipients, txs int }{{2500, 6000, 8000}, {300, 4000, 3000}} {
		restore := SetPrehookCreditIndexForTest(false)
		want := runPrehookEdgeBlock(t, sh.senders, sh.recipients, sh.txs)
		restore()
		for _, cut := range []int{0, 1, 2} {
			if testing.Short() && cut != 1 {
				continue
			}
			for _, mapOnly := range []bool{false, true} {
				tag := fmt.Sprintf("senders=%d recipients=%d cut=%d mapOnly=%v", sh.senders, sh.recipients, cut, mapOnly)
				func() {
					defer SetPrehookCutForTest(cut)()
					defer SetPrehookCreditIndexForTest(true)()
					mapOnlyRootForTest = mapOnly
					defer func() { mapOnlyRootForTest = false }()
					got := runPrehookEdgeBlock(t, sh.senders, sh.recipients, sh.txs)
					x := keptInIndex(got.post)
					if x.Len() != want.detached || x.Len() < detachMinPending {
						t.Fatalf("%s: %d credits in the index, %d detached", tag, x.Len(), want.detached)
					}
					comparePrehook(t, tag, want, got)
					n := requireSameReads(t, tag, want.post, got.post)
					t.Logf("%s: %d credits in the index, %d live, %d addresses read", tag, x.Len(), len(got.post.accts.live), n)
				}()
			}
		}
	}
}

// The random blocks of TestFinalizeFastMatchesSingleLoop with the index: zero
// credits, storage, creations with code, destructions and recreations beside
// the credits.
func TestCreditIndexRandomBlocks(t *testing.T) {
	defer SetFinalizeFastForTest(true)()
	defer SetFinalizeFastMinForTest(1)()
	used, code, slots := 0, 0, 0
	for seed := int64(1); seed <= 4; seed++ {
		restore := SetPrehookCreditIndexForTest(false)
		want := runFFBlock(t, seed, 30000, 12000, true)
		restore()
		restore = SetPrehookCreditIndexForTest(true)
		got := runFFBlock(t, seed, 30000, 12000, true)
		restore()
		tag := fmt.Sprintf("seed=%d", seed)
		requireSameFFBlock(t, tag, want, got)
		requireSameReads(t, tag, want.post, got.post)
		if keptInIndex(got.post) != nil {
			used++
		}
		code += len(got.post.code)
		slots += len(got.post.storage)
	}
	if used != 4 || code == 0 || slots == 0 {
		t.Fatalf("%d of 4 blocks used the index, %d codes, %d accounts with storage", used, code, slots)
	}
}

// With the hoisted detach (the configuration of the benchmark fleet), late
// credits included, and on the serial path a hoist falls back to.
func TestCreditIndexWithHoist(t *testing.T) {
	defer SetFinalizeFastForTest(true)()
	defer SetPrehookCutForTest(1)()
	defer func() { hoistBlockLateCredits = nil }()
	for name, f := range map[string]*bulkFixture{
		"bulk":      newBulkFixture(20000),
		"long-runs": newRandomShardFixture(7, 20000, 0.0002),
	} {
		// Absent accounts credited with nothing behind the last FinalizeTx
		// (which loads earlier ones): they end the block empty and unloaded.
		hoistBlockLateCredits = nil
		for i := 0; i < 40; i++ {
			a := testAddr("credited-nothing", i)
			f.known[a] = nil
			hoistBlockLateCredits = append(hoistBlockLateCredits, a)
		}
		for _, untracked := range []bool{false, true} {
			tag := fmt.Sprintf("%s untracked=%v", name, untracked)
			restore := SetPrehookCreditIndexForTest(false)
			want := runHoistBlock(t, f, true, untracked, 16)
			restore()
			restore = SetPrehookCreditIndexForTest(true)
			got := runHoistBlock(t, f, true, untracked, 16)
			restore()
			compareNJ(t, tag, want.out, got.out)
			requireSameReads(t, tag, want.out.post, got.out.post)
			if got.hoisted == untracked || got.late == 0 {
				t.Fatalf("%s: hoisted=%v late=%d", tag, got.hoisted, got.late)
			}
			x := keptInIndex(got.out.post)
			if x.Len() == 0 || x.Len() != want.detached {
				t.Fatalf("%s: %d credits in the index, %d detached", tag, x.Len(), want.detached)
			}
			empty := 0
			for i, a := range x.accts {
				if _, wiped := got.out.post.wiped[x.addrs[i]]; wiped != accountIsEmpty(a) {
					t.Fatalf("%s: credit %x wiped=%v, its account %+v", tag, x.addrs[i], wiped, a)
				}
				if accountIsEmpty(a) {
					empty++
				}
			}
			t.Logf("%s: %d credits in the index, %d empty", tag, x.Len(), empty)
			if empty < 40 {
				t.Fatalf("%s: %d credited accounts end empty, want 40", tag, empty)
			}
		}
	}
}

// Below detachMinPending credits a block takes today's path, from there on the
// index.
func TestCreditIndexThreshold(t *testing.T) {
	defer SetFinalizeFastForTest(true)()
	defer SetPrehookCreditIndexForTest(true)()
	for _, n := range []int{0, 1, detachMinPending - 1, detachMinPending, detachMinPending + 1} {
		store := map[types.Address]*account.StateAccount{}
		pf := NewAccountPrefetch(ffReader{accts: store, reads: new([]types.Address)})
		ibs := New(pf)
		ibs.SetAccountPrefetch(pf)
		ibs.SetDetachedPendingCredits(true)
		rc := &capturingRootComputer{}
		ibs.SetRootComputer(rc)
		seed := map[types.Address]*account.StateAccount{}
		for i := 0; i < n; i++ {
			a := testAddr("threshold", i)
			ibs.AddBalance(a, uint256.NewInt(uint64(i+1)))
			seed[a] = nil
		}
		pf.Seed(seed)
		var post *PostState
		ibs.SetRootPostStateHook(func(p *PostState) { post = p })
		ibs.IntermediateRoot()
		wantIdx := 0
		if n >= detachMinPending {
			wantIdx = n
		}
		if got := ibs.LastRootPrepPhases().Credits; got != wantIdx || keptInIndex(post).Len() != wantIdx || (rc.set != nil) != (wantIdx > 0) {
			t.Fatalf("%d credits: %d in the index, want %d", n, got, wantIdx)
		}
		if len(rc.accts) != n || post.Accounts() != n {
			t.Fatalf("%d credits: the root got %d, the post-state %d", n, len(rc.accts), post.Accounts())
		}
		dirty, _ := ibs.LastRootDirtySet()
		if len(dirty) != n {
			t.Fatalf("%d credits: LastRootDirtySet has %d", n, len(dirty))
		}
	}
}

// LastRootDirtySet, which a leader's own write replays, is the whole set.
func TestCreditIndexLastDirtySetIsWhole(t *testing.T) {
	defer SetFinalizeFastForTest(true)()
	run := func(on bool) (map[types.Address]*account.StateAccount, *capturingRootComputer) {
		defer SetPrehookCreditIndexForTest(on)()
		store := map[types.Address]*account.StateAccount{}
		pf := NewAccountPrefetch(ffReader{accts: store, reads: new([]types.Address)})
		ibs := New(pf)
		ibs.SetAccountPrefetch(pf)
		ibs.SetDetachedPendingCredits(true)
		rc := &capturingRootComputer{}
		ibs.SetRootComputer(rc)
		seed := map[types.Address]*account.StateAccount{}
		for i := 0; i < 5000; i++ {
			a := testAddr("whole", i)
			ibs.AddBalance(a, uint256.NewInt(uint64(i)))
			seed[a] = nil
			if i%50 == 0 {
				ibs.GetBalance(a) // live
			}
		}
		pf.Seed(seed)
		ibs.IntermediateRoot() // no post-state hook here
		m, _ := ibs.LastRootDirtySet()
		return m, rc
	}
	want, _ := run(false)
	got, rc := run(true)
	if rc.set == nil {
		t.Fatal("the index was not used")
	}
	if len(want) != 5000 || len(got) != len(want) {
		t.Fatalf("%d accounts, want %d", len(got), len(want))
	}
	for a, w := range want {
		if g := got[a]; g == nil || *g != *w {
			t.Fatalf("%x: %+v, want %+v", a, g, w)
		}
	}
}

// A dirty address among the credits, which the detach never leaves, sends the
// block down today's path.
func TestCreditIndexRefusesDirtyAddress(t *testing.T) {
	addrs := creditIndexShapes()["uniform"]
	accts, _ := creditIndexAccounts(addrs)
	s := New(ffReader{reads: new([]types.Address)})
	_, r0 := CreditIndexStats()
	if x, _ := s.indexCredits(&pendingCredits{addrs: addrs, accts: accts}, addrs[777:778]); x != nil {
		t.Fatal("an index with a dirty address in it")
	}
	if _, r := CreditIndexStats(); r != r0+1 || s.rootPrep.Credits != 0 {
		t.Fatalf("not counted: %d", r-r0)
	}
	if x, _ := s.indexCredits(&pendingCredits{addrs: addrs, accts: accts}, []types.Address{{1}}); x == nil {
		t.Fatal("no index without one")
	}
}

// Round S141's change-over with an index: a child that began on the parent's
// early snapshot reads the store after the parent's root is in it, and must
// take the answer of the complete post-state, whose accounts are in the index.
func TestEarlySnapshotChangesOverToIndex(t *testing.T) {
	addr := types.HexToAddress("0x3ae6a13809d7b89df2f6f240cb554a791365fdf2")
	src := &raceEarlySource{addr: addr}
	src.delta.SetUint64(4)
	post := &account.StateAccount{Initialised: true}
	post.Balance.SetUint64(0x2af0 + 4)
	x, _ := newCreditIndex([]types.Address{addr}, []*account.StateAccount{post})
	full := &PostState{accts: &RootAccounts{live: map[types.Address]*account.StateAccount{}, credits: x}}
	r := NewPostStateReader(NewEarlyPostState(src), &advancingBase{src: src, full: full, pre: 0x2af0})
	for i := 0; i < 2; i++ { // changing over, and once it has
		acc, err := r.ReadAccountData(addr)
		if err != nil {
			t.Fatal(err)
		}
		if acc == nil || acc.Balance.Uint64() != 0x2af0+4 {
			t.Fatalf("read %d: %+v, want the credit applied once", i, acc)
		}
	}
}

// The counters of the import line count one address in sixteen, each by the
// part that answered.
func TestCreditIndexReadCounters(t *testing.T) {
	mk := func(first, last byte) types.Address { return types.Address{0: first, 19: last} }
	acc := &account.StateAccount{Initialised: true, Nonce: 1}
	x, _ := newCreditIndex([]types.Address{mk(1, 0), mk(2, 1)}, []*account.StateAccount{acc, acc})
	ps := &PostState{accts: &RootAccounts{live: map[types.Address]*account.StateAccount{mk(3, 0): acc}, credits: x}}
	r := NewPostStateReader(ps, markedBase{})
	l0, i0, b0 := CreditIndexReads()
	for _, a := range []types.Address{mk(1, 0), mk(2, 1), mk(3, 0), mk(3, 16), mk(4, 0), mk(4, 2)} {
		if _, err := r.ReadAccountData(a); err != nil {
			t.Fatal(err)
		}
	}
	l, i, b := CreditIndexReads()
	if l-l0 != 1 || i-i0 != 1 || b-b0 != 2 {
		t.Fatalf("map %d index %d base %d, want 1 1 2", l-l0, i-i0, b-b0)
	}
}

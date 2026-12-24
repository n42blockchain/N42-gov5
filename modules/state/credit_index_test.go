// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import (
	"math/rand"
	"sort"
	"sync"
	"testing"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
)

// creditIndexShapes are address sets that fill the prefix table in every way:
// uniform ones, all in one bucket, both ends of the table, and a few buckets
// with gaps between them.
func creditIndexShapes() map[string][]types.Address {
	rng := rand.New(rand.NewSource(11))
	random := func(n int, set func(i int, a *types.Address)) []types.Address {
		seen := map[types.Address]struct{}{}
		for i := 0; len(seen) < n; i++ {
			var a types.Address
			rng.Read(a[:])
			set(i, &a)
			seen[a] = struct{}{}
		}
		return sortedAddresses(seen)
	}
	ends := random(3000, func(i int, a *types.Address) {
		v := byte(0)
		if i%2 == 0 {
			v = 0xff
		}
		a[0], a[1] = v, v
	})
	return map[string][]types.Address{
		"one":     {{7}},
		"zero":    {{}},
		"last":    {{0xff, 0xff, 0xff}},
		"uniform": random(20000, func(int, *types.Address) {}),
		// Chosen addresses: they differ only behind the table's bits, and here
		// only behind the eight bytes compared first.
		"onePrefix": random(9000, func(_ int, a *types.Address) { copy(a[:], []byte{9, 8, 7, 6, 5, 4, 3, 2, 1}) }),
		"ends":      ends,
		"gaps":      random(5000, func(i int, a *types.Address) { a[0], a[1] = byte(i%3)*90, byte(i%5) }),
	}
}

func creditIndexAccounts(addrs []types.Address) (accts []*account.StateAccount, empty []types.Address) {
	for i := range addrs {
		a := account.NewAccount()
		a.CodeHash = emptyCodeHashH
		if i%7 != 3 {
			a.Balance.SetUint64(uint64(i + 1))
		} else {
			empty = append(empty, addrs[i])
		}
		accts = append(accts, &a)
	}
	return accts, empty
}

// The index answers every address it was built from with that very account,
// nothing for the neighbours of each, and lists the empty accounts.
func TestCreditIndexGet(t *testing.T) {
	for name, addrs := range creditIndexShapes() {
		t.Run(name, func(t *testing.T) {
			accts, empty := creditIndexAccounts(addrs)
			x, gotEmpty := newCreditIndex(addrs, accts)
			if x == nil || x.Len() != len(addrs) {
				t.Fatalf("no index of %d addresses", len(addrs))
			}
			if len(gotEmpty) != len(empty) {
				t.Fatalf("%d empty accounts, want %d", len(gotEmpty), len(empty))
			}
			for i := range empty {
				if gotEmpty[i] != empty[i] {
					t.Fatalf("empty account %d is %x, want %x", i, gotEmpty[i], empty[i])
				}
			}
			in := make(map[types.Address]*account.StateAccount, len(addrs))
			for i, a := range addrs {
				in[a] = accts[i]
			}
			for i, a := range addrs {
				if x.get(a) != accts[i] {
					t.Fatalf("address %d %x: not its account", i, a)
				}
				for _, d := range []int{-1, 1} {
					if b, ok := neighbourAddress(a, d); ok && x.get(b) != in[b] {
						t.Fatalf("neighbour %x of %x: another answer than the map", b, a)
					}
				}
			}
			for p := 0; p < creditIndexPrefixes; p += 37 {
				a := types.Address{byte(p >> 8), byte(p), 1}
				if x.get(a) != in[a] {
					t.Fatalf("prefix %x: another answer than the map", p)
				}
			}
			gotAddrs, gotAccts := x.Range(0, x.Len())
			if len(gotAddrs) != len(addrs) || len(gotAccts) != len(addrs) || gotAccts[len(addrs)-1] != accts[len(addrs)-1] {
				t.Fatal("Range over all is not the set")
			}
			if !x.holdsAny([]types.Address{{0xfe, 1}, addrs[len(addrs)/2]}) {
				t.Fatal("holdsAny misses a member")
			}
			if b, ok := neighbourAddress(addrs[0], -1); ok && x.holdsAny([]types.Address{b}) {
				t.Fatal("holdsAny finds an address below the first")
			}
		})
	}
}

// neighbourAddress is a plus d, false where that leaves the address space.
func neighbourAddress(a types.Address, d int) (types.Address, bool) {
	for i := len(a) - 1; i >= 0; i-- {
		v := int(a[i]) + d
		a[i] = byte(v)
		if v >= 0 && v <= 255 {
			return a, true
		}
	}
	return a, false
}

// A list that isn't one of distinct addresses in order, each with an account,
// gives no index: the caller then builds the map.
func TestCreditIndexRefuses(t *testing.T) {
	good := creditIndexShapes()["uniform"]
	for _, at := range []int{1, len(good) / 2, len(good) - 1} {
		for name, spoil := range map[string]func(a []types.Address, c []*account.StateAccount){
			"twice":     func(a []types.Address, _ []*account.StateAccount) { a[at] = a[at-1] },
			"order":     func(a []types.Address, _ []*account.StateAccount) { a[at], a[at-1] = a[at-1], a[at] },
			"noAccount": func(_ []types.Address, c []*account.StateAccount) { c[at] = nil },
		} {
			addrs := append([]types.Address(nil), good...)
			accts, _ := creditIndexAccounts(addrs)
			spoil(addrs, accts)
			if x, _ := newCreditIndex(addrs, accts); x != nil {
				t.Fatalf("%s at %d: an index", name, at)
			}
		}
	}
	accts, _ := creditIndexAccounts(good)
	if x, _ := newCreditIndex(good, accts[1:]); x != nil {
		t.Fatal("an index with an account missing")
	}
	if x, _ := newCreditIndex(nil, nil); x != nil {
		t.Fatal("an index of nothing")
	}
}

// A set in two parts answers as the one map does, and gives that map to any
// number of callers at once.
func TestRootAccountsParts(t *testing.T) {
	addrs := creditIndexShapes()["uniform"]
	accts, _ := creditIndexAccounts(addrs)
	want := map[types.Address]*account.StateAccount{}
	live := map[types.Address]*account.StateAccount{}
	var ca []types.Address
	var cc []*account.StateAccount
	for i, a := range addrs {
		acc := accts[i]
		if i%10 == 0 { // a live object, every third deleted
			if i%30 == 0 {
				acc = nil
			}
			live[a] = acc
		} else {
			ca, cc = append(ca, a), append(cc, acc)
		}
		want[a] = acc
	}
	x, _ := newCreditIndex(ca, cc)
	set := &RootAccounts{live: live, credits: x}
	check := func(a types.Address) {
		w, wok := want[a]
		if g, ok := set.get(a); g != w || ok != wok {
			t.Fatalf("%x: %v %v, want %v %v", a, g, ok, w, wok)
		}
	}
	for _, a := range addrs {
		check(a)
		b, _ := neighbourAddress(a, 1)
		check(b)
	}
	if set.Len() != len(want) {
		t.Fatalf("%d accounts, want %d", set.Len(), len(want))
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := set.Map()
			if len(m) != len(want) {
				t.Errorf("the map holds %d accounts, want %d", len(m), len(want))
			}
			for a, w := range want {
				if g, ok := m[a]; !ok || g != w {
					t.Errorf("%x: the map has another account", a)
					return
				}
			}
		}()
	}
	wg.Wait()
	if len(live) != (len(addrs)+9)/10 {
		t.Fatal("the live part changed")
	}

	ps := &PostState{accts: set}
	if !ps.HoldsAccounts(live, x) || ps.HoldsAccounts(live, nil) || ps.HoldsAccounts(set.Map(), nil) || ps.HoldsAccounts(set.Map(), x) {
		t.Fatal("HoldsAccounts must take exactly the two parts")
	}
	if !sort.SliceIsSorted(ca, func(i, j int) bool { return compareAddresses(ca[i], ca[j]) < 0 }) {
		t.Fatal("the credits' addresses were reordered")
	}
}

// BenchmarkRootAccountsGet reads the 304,992 credited and 7,968 live accounts
// of a line G block in random order on one goroutine, from the one map and from
// the map and the index, copying each account as a reader does.
func BenchmarkRootAccountsGet(b *testing.B) {
	const credited, live = 304992, 7968
	rng := rand.New(rand.NewSource(5))
	seen := make(map[types.Address]struct{}, credited+live)
	for len(seen) < credited+live {
		var a types.Address
		rng.Read(a[:])
		seen[a] = struct{}{}
	}
	addrs := sortedAddresses(seen)
	slab := make([]account.StateAccount, len(addrs))
	all := make(map[types.Address]*account.StateAccount, len(addrs))
	objs := make(map[types.Address]*account.StateAccount, live)
	var ca []types.Address
	var cc []*account.StateAccount
	for i, a := range addrs {
		slab[i].Balance.SetUint64(uint64(i + 1))
		all[a] = &slab[i]
		if i%39 == 0 && len(objs) < live {
			objs[a] = &slab[i]
		} else {
			ca, cc = append(ca, a), append(cc, &slab[i])
		}
	}
	x, _ := newCreditIndex(ca, cc)
	order := rng.Perm(len(addrs))
	for _, c := range []struct {
		name string
		set  *RootAccounts
	}{{"map", &RootAccounts{live: all}}, {"index", &RootAccounts{live: objs, credits: x}}} {
		b.Run(c.name, func(b *testing.B) {
			var sum uint64
			for i := 0; i < b.N; i++ {
				acc, ok := c.set.get(addrs[order[i%len(order)]])
				if !ok {
					b.Fatal("absent")
				}
				cp := *acc
				sum += cp.Balance.Uint64()
			}
			if sum == 0 {
				b.Fatal("nothing read")
			}
		})
	}
}

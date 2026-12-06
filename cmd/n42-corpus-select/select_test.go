package main

import (
	"math/rand"
	"sort"
	"testing"
)

func blk(n, gas, txs uint64) Block { return Block{Number: n, GasUsed: gas, Txs: txs} }

func gasBetter() func(a, b *Block) bool { return RankedCategories()[0].Better }

func TestTopKMatchesFullSort(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	var all []Block
	top := NewTopK(16, gasBetter())
	for n := uint64(1); n <= 5000; n++ {
		b := blk(n, uint64(r.Intn(50)), 0) // many ties
		all = append(all, b)
		top.Offer(b)
	}
	better := gasBetter()
	sort.Slice(all, func(i, j int) bool { return better(&all[i], &all[j]) })
	got := top.Sorted()
	if len(got) != 16 {
		t.Fatalf("len %d", len(got))
	}
	for i := range got {
		if got[i].Number != all[i].Number {
			t.Fatalf("rank %d: got %d want %d", i, got[i].Number, all[i].Number)
		}
	}
}

func TestTieGoesToLowestNumber(t *testing.T) {
	top := NewTopK(2, gasBetter())
	for _, n := range []uint64{9, 3, 7, 1, 5} {
		top.Offer(blk(n, 100, 1))
	}
	got := top.Sorted()
	if got[0].Number != 1 || got[1].Number != 3 {
		t.Fatalf("got %d,%d", got[0].Number, got[1].Number)
	}
}

func TestOfferOrderIndependent(t *testing.T) {
	var bs []Block
	for n := uint64(1); n <= 200; n++ {
		bs = append(bs, blk(n, n%7, 0))
	}
	a, b := NewTopK(10, gasBetter()), NewTopK(10, gasBetter())
	for _, x := range bs {
		a.Offer(x)
	}
	for i := len(bs) - 1; i >= 0; i-- {
		b.Offer(bs[i])
	}
	ga, gb := a.Sorted(), b.Sorted()
	for i := range ga {
		if ga[i].Number != gb[i].Number {
			t.Fatalf("rank %d differs: %d vs %d", i, ga[i].Number, gb[i].Number)
		}
	}
}

func TestPickSkipsTaken(t *testing.T) {
	taken := map[uint64]bool{2: true}
	got := Pick([]Block{blk(1, 0, 0), blk(2, 0, 0), blk(3, 0, 0)}, 2, taken)
	if len(got) != 2 || got[0].Number != 1 || got[1].Number != 3 || !taken[3] {
		t.Fatalf("got %+v", got)
	}
}

func TestSelectDedupAndCounts(t *testing.T) {
	ranked := map[string][]Block{}
	// One block (number 1) leads every ranking; de-dup must give it to gas only.
	for _, c := range RankedCategories() {
		var l []Block
		for n := uint64(1); n <= 64; n++ {
			l = append(l, Block{Number: n, GasUsed: 100, Txs: 0, Targets: 1})
		}
		ranked[c.Name] = l
	}
	var fork []ForkCand
	for n := uint64(500); n < 520; n++ {
		fork = append(fork, ForkCand{Block: Block{Number: n}, Note: "f"})
	}
	es := Select(Inputs{Ranked: ranked, Fork: fork})
	want := map[string]int{CatGas: 16, CatStorage: 12, CatContract: 12, CatTxs: 8, CatEmpty: 4, CatSyscall: 4, CatFork: 8}
	got := map[string]int{}
	seen := map[uint64]string{}
	for _, e := range es {
		got[e.Category]++
		if prev, dup := seen[e.Number]; dup {
			t.Fatalf("block %d in %s and %s", e.Number, prev, e.Category)
		}
		seen[e.Number] = e.Category
	}
	for c, n := range want {
		if got[c] != n {
			t.Errorf("%s: got %d want %d", c, got[c], n)
		}
	}
	if len(es) != 64 {
		t.Fatalf("total %d", len(es))
	}
	if es[0].Category != CatGas || es[0].Number != 1 {
		t.Fatalf("first entry %+v", es[0])
	}
}

func TestSelectSyscallFromForkBlocks(t *testing.T) {
	ranked := map[string][]Block{CatEmpty: {blk(1, 0, 0), blk(2, 0, 0), blk(3, 0, 0), blk(4, 0, 0), blk(5, 0, 0), blk(6, 0, 0), blk(7, 0, 0)}}
	es := Select(Inputs{Ranked: ranked, SyscallBlocks: []Block{blk(900, 0, 0), blk(901, 0, 0)}})
	var sys []uint64
	for _, e := range es {
		if e.Category == CatSyscall {
			sys = append(sys, e.Number)
		}
	}
	// 2 real fork blocks first, then the next 2 empties after the 4 empty picks.
	want := []uint64{900, 901, 5, 6}
	if len(sys) != 4 {
		t.Fatalf("sys %v", sys)
	}
	for i := range want {
		if sys[i] != want[i] {
			t.Fatalf("sys %v want %v", sys, want)
		}
	}
}

func TestForkCandidatesWindow(t *testing.T) {
	c := forkCandidates([]fork{{Name: "a", Activation: 100}, {Name: "b", Activation: 100}}, 1000)
	if c[0].num != 100 || c[1].num != 99 || c[2].num != 101 || c[3].num != 98 {
		t.Fatalf("window %+v", c[:4])
	}
	if c[0].note == "" {
		t.Fatal("missing note")
	}
	// Bounds: block 0 and blocks above hi are never offered.
	for _, w := range forkCandidates([]fork{{Name: "a", Activation: 2}}, 3) {
		if w.num < 1 || w.num > 3 {
			t.Fatalf("out of range %d", w.num)
		}
	}
}

func TestParseForks(t *testing.T) {
	raw := []byte(`{"chainId":94,"homesteadBlock":0,"eip150Hash":"0x00","beijingBlock":770000,"cancunTime":5000,"pragueTime":null}`)
	forks, genesis, id, err := parseForks(raw, func(ts uint64) (uint64, bool) { return ts / 10, true })
	if err != nil || id != 94 {
		t.Fatalf("%v %d", err, id)
	}
	if len(genesis) != 1 || genesis[0] != "homestead" {
		t.Fatalf("genesis %v", genesis)
	}
	if len(forks) != 2 || forks[0].Name != "cancun" || forks[0].Activation != 500 || !forks[0].Syscall || forks[1].Activation != 770000 || forks[1].Syscall {
		t.Fatalf("forks %+v", forks)
	}
}

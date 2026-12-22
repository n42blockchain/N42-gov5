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
	// Every ranking lists blocks 1..64 in the same order; de-dup must give
	// each block to exactly one category.
	for _, c := range RankedCategories() {
		var l []Block
		for n := uint64(1); n <= 64; n++ {
			l = append(l, Block{Number: n, GasUsed: 100, Txs: 0, Targets: 1})
		}
		ranked[c.Name] = l
	}
	fork := []ForkCand{{Block: Block{Number: 500}, Note: "f"}, {Block: Block{Number: 501}, Note: "f"}, {Block: Block{Number: 502}}}
	es := Select(Inputs{Ranked: ranked, Fork: fork})
	want := map[string]int{CatFork: 2, CatEmpty: 2, CatGas: 12, CatTxs: 8, CatBytes: 8, CatSenders: 8, CatStorage: 12, CatContract: 12}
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
	// Order: fork first, then empty, then gas takes the next free blocks.
	if es[0].Category != CatFork || es[0].Number != 500 || es[2].Category != CatEmpty || es[2].Number != 1 || es[4].Category != CatGas || es[4].Number != 3 {
		t.Fatalf("order %+v %+v %+v", es[0], es[2], es[4])
	}
}

func TestEmptyIsLowestNumbers(t *testing.T) {
	top := NewTopK(4, RankedCategories()[6].Better)
	if RankedCategories()[6].Name != CatEmpty {
		t.Fatal("index")
	}
	for _, n := range []uint64{9, 3, 7, 1, 5} {
		top.Offer(blk(n, 0, 0))
	}
	got := top.Sorted()
	if got[0].Number != 1 || got[3].Number != 7 {
		t.Fatalf("%v", got)
	}
}

func TestProxyCategoriesAreLabelled(t *testing.T) {
	for _, c := range categoryInfos() {
		proxy := c.Name == CatStorage || c.Name == CatContract
		if c.Exact == proxy || (proxy && c.Limitation == "") {
			t.Errorf("%s: exact=%v limitation=%q", c.Name, c.Exact, c.Limitation)
		}
	}
}

func TestForkCandidatesAreFirstBlockAndSuccessor(t *testing.T) {
	c := forkCandidates([]fork{{Name: "a", Activation: 100}, {Name: "b", Activation: 100}}, 1000)
	if len(c) != 2 || c[0].num != 100 || c[1].num != 101 || c[0].note == "" {
		t.Fatalf("%+v", c)
	}
	for _, w := range forkCandidates([]fork{{Name: "a", Activation: 3}}, 3) {
		if w.num > 3 {
			t.Fatalf("out of range %d", w.num)
		}
	}
}

func TestEthBlockSizeMatchesEncoding(t *testing.T) {
	hdr := make([]byte, 600)
	legacy := append([]byte{0xf8, 0x6e}, make([]byte, 110)...)
	typedSmall := append([]byte{0x02}, make([]byte, 117)...)
	typedBig := append([]byte{0x02}, make([]byte, 2000)...)
	for _, encs := range [][][]byte{nil, {legacy}, {typedSmall, legacy, typedBig}, {typedBig, typedBig, typedBig}} {
		for _, wd := range []bool{false, true} {
			if got, want := ethBlockSize(len(hdr), encs, wd), uint64(len(ethBlockEncode(hdr, encs, wd))); got != want {
				t.Fatalf("size %d != encoded %d (txs %d wd %v)", got, want, len(encs), wd)
			}
		}
	}
	// Empty block: list(header, empty list, empty uncles).
	if out := ethBlockEncode([]byte{0xc0}, nil, false); string(out) != string([]byte{0xc3, 0xc0, 0xc0, 0xc0}) {
		t.Fatalf("%x", out)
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
	if len(forks) != 2 || forks[0].Name != "cancun" || forks[0].Activation != 500 || forks[1].Activation != 770000 {
		t.Fatalf("forks %+v", forks)
	}
}

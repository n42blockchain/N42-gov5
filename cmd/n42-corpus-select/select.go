package main

import (
	"container/heap"
	"sort"
)

// Block holds the per-block metrics used by the selection rules.
type Block struct {
	Number   uint64 `json:"number"`
	Hash     string `json:"hash"`
	Time     uint64 `json:"timestamp"`
	GasUsed  uint64 `json:"gas_used"`
	Txs      uint64 `json:"txs"`              // user transactions (system txs excluded)
	Targets  uint64 `json:"targets"`          // distinct non-nil tx.To plus contract-creation txs
	Bytes    uint64 `json:"block_bytes"`      // length of the eth-form block RLP
	Senders  uint64 `json:"distinct_senders"` // distinct senders over user txs
	StoSlots uint64 `json:"sto_slots"`        // distinct (addr, slot) in the retained StorageChangeSet rows
	Excess   uint64 `json:"excess_gas"`
}

// Category names.
const (
	CatGas      = "gas_used"
	CatTxs      = "tx_count"
	CatBytes    = "block_bytes"
	CatSenders  = "distinct_senders"
	CatStorage  = "storage_writes"
	CatContract = "contracts_touched"
	CatEmpty    = "empty"
	CatFork     = "fork_boundary"
)

// SelectionOrder is the de-duplication order: a block taken by a category is
// skipped by every later one.
var SelectionOrder = []string{CatFork, CatEmpty, CatGas, CatTxs, CatBytes, CatSenders, CatStorage, CatContract}

// ForkQuota is the number of fork-boundary blocks.
const ForkQuota = 2

// CategorySpec describes one ranked category.
type CategorySpec struct {
	Name  string
	Quota int
	// Exact is false for proxy categories; Limitation then says why.
	Exact      bool
	Limitation string
	// Eligible filters blocks that may enter the category.
	Eligible func(*Block) bool
	// Better reports whether a ranks strictly ahead of b. It must be a total
	// order; every implementation ends with the lowest block number winning.
	Better func(a, b *Block) bool
}

func all(*Block) bool { return true }

func isEmpty(b *Block) bool { return b.Txs == 0 }

// byMetric ranks by a descending metric, ties to the lowest number.
func byMetric(f func(*Block) uint64) func(a, b *Block) bool {
	return func(a, b *Block) bool {
		if x, y := f(a), f(b); x != y {
			return x > y
		}
		return a.Number < b.Number
	}
}

// RankedCategories returns the streamed categories (all but fork_boundary).
func RankedCategories() []CategorySpec {
	return []CategorySpec{
		{Name: CatGas, Quota: 12, Exact: true, Eligible: func(b *Block) bool { return b.GasUsed > 0 },
			Better: byMetric(func(b *Block) uint64 { return b.GasUsed })},
		{Name: CatTxs, Quota: 8, Exact: true, Eligible: func(b *Block) bool { return b.Txs > 0 },
			Better: byMetric(func(b *Block) uint64 { return b.Txs })},
		{Name: CatBytes, Quota: 8, Exact: true, Eligible: all,
			Better: byMetric(func(b *Block) uint64 { return b.Bytes })},
		{Name: CatSenders, Quota: 8, Exact: true, Eligible: func(b *Block) bool { return b.Senders > 0 },
			Better: byMetric(func(b *Block) uint64 { return b.Senders })},
		{Name: CatStorage, Quota: 12, Exact: false, Eligible: all,
			Limitation: "proxy, v0: ranks by distinct (addr, slot) in the retained StorageChangeSet rows (2,083 blocks only; receipts and account changesets stop at block 11,904,401), then by excess_gas = gasUsed - 21000*txs; not the chain's top-K by storage writes",
			Better: func(a, b *Block) bool {
				if a.StoSlots != b.StoSlots {
					return a.StoSlots > b.StoSlots
				}
				if a.Excess != b.Excess {
					return a.Excess > b.Excess
				}
				return a.Number < b.Number
			}},
		{Name: CatContract, Quota: 12, Exact: false, Eligible: func(b *Block) bool { return b.Targets > 0 },
			Limitation: "proxy, v0: distinct non-nil tx.To plus contract-creation txs, with no code lookup; not the chain's top-K by contracts touched",
			Better:     byMetric(func(b *Block) uint64 { return b.Targets })},
		{Name: CatEmpty, Quota: 2, Exact: true, Eligible: isEmpty,
			Better: func(a, b *Block) bool { return a.Number < b.Number }},
	}
}

// TopK keeps the k best blocks under a total order in O(k) memory.
type TopK struct {
	k      int
	better func(a, b *Block) bool
	h      worstHeap
}

type worstHeap struct {
	items  []Block
	better func(a, b *Block) bool
}

func (h worstHeap) Len() int { return len(h.items) }

// The root is the worst kept block.
func (h worstHeap) Less(i, j int) bool { return h.better(&h.items[j], &h.items[i]) }
func (h worstHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *worstHeap) Push(x any)        { h.items = append(h.items, x.(Block)) }
func (h *worstHeap) Pop() any {
	n := len(h.items)
	x := h.items[n-1]
	h.items = h.items[:n-1]
	return x
}

func NewTopK(k int, better func(a, b *Block) bool) *TopK {
	return &TopK{k: k, better: better, h: worstHeap{better: better}}
}

// Offer considers b for the set.
func (t *TopK) Offer(b Block) {
	if len(t.h.items) < t.k {
		heap.Push(&t.h, b)
		return
	}
	if t.better(&b, &t.h.items[0]) {
		t.h.items[0] = b
		heap.Fix(&t.h, 0)
	}
}

// Sorted returns the kept blocks, best first.
func (t *TopK) Sorted() []Block {
	out := append([]Block(nil), t.h.items...)
	sort.Slice(out, func(i, j int) bool { return t.better(&out[i], &out[j]) })
	return out
}

// Entry is one selected block.
type Entry struct {
	Category string `json:"category"`
	Rank     int    `json:"rank"`
	Note     string `json:"note,omitempty"`
	Block
}

// Pick walks a best-first candidate list and returns up to quota blocks not
// yet taken, marking them taken.
func Pick(cands []Block, quota int, taken map[uint64]bool) []Block {
	var out []Block
	for _, b := range cands {
		if len(out) == quota {
			break
		}
		if taken[b.Number] {
			continue
		}
		taken[b.Number] = true
		out = append(out, b)
	}
	return out
}

// ForkCand is a fork-boundary candidate with its label (fork name and offset).
type ForkCand struct {
	Block
	Note string
}

// Inputs gathered by the pass.
type Inputs struct {
	Ranked map[string][]Block // best-first lists, capacity >= total picks
	Fork   []ForkCand         // fork-boundary candidates, in preference order
}

// Select applies SelectionOrder with de-duplication.
func Select(in Inputs) []Entry {
	taken := map[uint64]bool{}
	quota := map[string]int{}
	for _, c := range RankedCategories() {
		quota[c.Name] = c.Quota
	}
	var out []Entry
	for _, name := range SelectionOrder {
		if name == CatFork {
			n := 0
			for _, f := range in.Fork {
				if n == ForkQuota {
					break
				}
				if taken[f.Number] {
					continue
				}
				taken[f.Number] = true
				n++
				out = append(out, Entry{Category: CatFork, Rank: n, Note: f.Note, Block: f.Block})
			}
			continue
		}
		for i, b := range Pick(in.Ranked[name], quota[name], taken) {
			out = append(out, Entry{Category: name, Rank: i + 1, Block: b})
		}
	}
	return out
}

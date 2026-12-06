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
	Txs      uint64 `json:"txs"`       // user transactions (system txs excluded)
	Targets  uint64 `json:"targets"`   // distinct non-nil tx.To plus contract-creation txs
	StoSlots uint64 `json:"sto_slots"` // distinct (addr, slot) in the retained StorageChangeSet rows
	Excess   uint64 `json:"excess_gas"`
}

// Category names, in the de-duplication order.
const (
	CatGas      = "gas_used"
	CatStorage  = "storage_writes"
	CatContract = "contracts_touched"
	CatTxs      = "tx_count"
	CatEmpty    = "empty"
	CatSyscall  = "system_call_only"
	CatFork     = "fork_boundary"
)

// CategorySpec describes one ranked category.
type CategorySpec struct {
	Name  string
	Quota int
	// Eligible filters blocks that may enter the category.
	Eligible func(*Block) bool
	// Better reports whether a ranks strictly ahead of b. It must be a total
	// order; every implementation ends with the lowest block number winning.
	Better func(a, b *Block) bool
}

func all(*Block) bool { return true }

func isEmpty(b *Block) bool { return b.Txs == 0 }

// RankedCategories returns the streamed categories in de-duplication order.
// Empty is followed by the syscall fill, which re-uses the empty ranking.
func RankedCategories() []CategorySpec {
	return []CategorySpec{
		{CatGas, 16, func(b *Block) bool { return b.GasUsed > 0 }, func(a, b *Block) bool {
			if a.GasUsed != b.GasUsed {
				return a.GasUsed > b.GasUsed
			}
			return a.Number < b.Number
		}},
		{CatStorage, 12, all, func(a, b *Block) bool {
			if a.StoSlots != b.StoSlots {
				return a.StoSlots > b.StoSlots
			}
			if a.Excess != b.Excess {
				return a.Excess > b.Excess
			}
			return a.Number < b.Number
		}},
		{CatContract, 12, func(b *Block) bool { return b.Targets > 0 }, func(a, b *Block) bool {
			if a.Targets != b.Targets {
				return a.Targets > b.Targets
			}
			return a.Number < b.Number
		}},
		{CatTxs, 8, func(b *Block) bool { return b.Txs > 0 }, func(a, b *Block) bool {
			if a.Txs != b.Txs {
				return a.Txs > b.Txs
			}
			return a.Number < b.Number
		}},
		{CatEmpty, 4, isEmpty, func(a, b *Block) bool { return a.Number < b.Number }},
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

// Selection inputs gathered by the pass.
type Inputs struct {
	Ranked map[string][]Block // best-first lists, capacity >= total picks
	Fork   []ForkCand         // fork-boundary candidates, in preference order
	// SyscallForks is true when the chain has forks that add block-start
	// system calls; then SyscallBlocks holds their first blocks.
	SyscallBlocks []Block
}

// Select applies the category order with de-duplication.
func Select(in Inputs) []Entry {
	taken := map[uint64]bool{}
	var out []Entry
	add := func(cat string, bs []Block, note string) {
		for i, b := range bs {
			out = append(out, Entry{Category: cat, Rank: i + 1, Note: note, Block: b})
		}
	}
	for _, c := range RankedCategories() {
		if c.Name == CatEmpty {
			// The first 4 picks are the empty category, the next 4 fill the
			// system-call-only category when no syscall fork supplies blocks.
			empties := Pick(in.Ranked[CatEmpty], 4, taken)
			add(CatEmpty, empties, "")
			sys := Pick(in.SyscallBlocks, 4, taken)
			if len(sys) < 4 {
				fill := Pick(in.Ranked[CatEmpty], 4-len(sys), taken)
				add(CatSyscall, sys, "first block after a system-call fork")
				for i, b := range fill {
					out = append(out, Entry{Category: CatSyscall, Rank: len(sys) + i + 1, Note: "fill: no fork adds block-start system calls; next empty block", Block: b})
				}
			} else {
				add(CatSyscall, sys, "first block after a system-call fork")
			}
			continue
		}
		add(c.Name, Pick(in.Ranked[c.Name], c.Quota, taken), "")
	}
	n := 0
	for _, f := range in.Fork {
		if n == 8 {
			break
		}
		if taken[f.Number] {
			continue
		}
		taken[f.Number] = true
		n++
		out = append(out, Entry{Category: CatFork, Rank: n, Note: f.Note, Block: f.Block})
	}
	return out
}

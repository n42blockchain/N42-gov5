// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"sort"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// TestParallelDiffRepro: the minimal blocks behind the differences
// TestParallelRandomDiff finds, each padded with plain transfers to five
// transactions so it takes the parallel path, run through the same harness
// (serial StateProcessor.Process against ProcessParallel, QMDB state root,
// persisted rows). A case fails when the two paths differ in the state root,
// gas, receipts or persisted rows; every case below fails on perf/g5-s2
// @ f71e2401 except the controls marked "match".
func TestParallelDiffRepro(t *testing.T) {
	type rcase struct {
		cfg   string
		build func(w *pdWorld) []pdSpec
	}
	pad := func(w *pdWorld, specs ...pdSpec) []pdSpec {
		for i := 0; len(specs) < 5; i++ {
			specs = append(specs, pdSpec{kind: pdTransfer, sender: 8 + i, to: w.hot[i%len(w.hot)], value: 1, txType: 2, comment: "eth"})
		}
		return specs
	}
	call := func(sender int, to types.Address, data []byte, c string) pdSpec {
		return pdSpec{kind: pdCall, sender: sender, to: to, data: data, txType: 2, comment: c}
	}
	set := func(w *pdWorld, sender, deleg int, target types.Address) pdSpec {
		return pdSpec{kind: pdSetCode, sender: sender, to: w.hot[0], txType: 4, auths: []pdAuth{{deleg: deleg, target: target}}, comment: "setcode"}
	}
	cases := map[string]rcase{
		// EIP-7702 (chain-94 rules): a delegation cleared by a later
		// transaction of the same block survives in parallel.
		"7702 set then clear": {"osaka-netchange", func(w *pdWorld) []pdSpec {
			return pad(w, set(w, 0, 0, w.tools[1]), set(w, 1, 0, types.Address{}))
		}},
		"7702 set only (match)": {"osaka-netchange", func(w *pdWorld) []pdSpec {
			return pad(w, set(w, 0, 0, w.tools[1]))
		}},
		"7702 set then other target (match)": {"osaka-netchange", func(w *pdWorld) []pdSpec {
			return pad(w, set(w, 0, 0, w.tools[1]), set(w, 1, 0, w.tools[2]))
		}},
		// The same delegation cleared in a later block (it was set at
		// genesis): the common production shape of a clear.
		"7702 clear of a delegation from an earlier block": {"osaka-netchange", func(w *pdWorld) []pdSpec {
			return pad(w, set(w, 0, len(w.delegs), types.Address{}))
		}},
		"7702 re-point a delegation from an earlier block (match?)": {"osaka-netchange", func(w *pdWorld) []pdSpec {
			return pad(w, set(w, 0, len(w.delegs), w.tools[2]))
		}},
		"7702 clear twice (match)": {"osaka-netchange", func(w *pdWorld) []pdSpec {
			return pad(w, set(w, 0, 0, types.Address{}), set(w, 1, 0, types.Address{}))
		}},
		// Pre-Cancun SELFDESTRUCT: a slot written by an earlier transaction
		// of the block survives the destruct in parallel once a later
		// transaction funds the destroyed account again.
		"pre-Cancun write then selfdestruct": {"shanghai", func(w *pdWorld) []pdSpec {
			return pad(w,
				call(0, w.tools[0], pdWords(pdOpAdd, 0x104, 1), "add"),
				call(1, w.tools[0], pdWords(pdOpDestruct, w.hot[0]), "selfdestruct"),
				pdSpec{kind: pdTransfer, sender: 2, to: w.tools[0], value: 1000, txType: 2, comment: "refund the destroyed account"})
		}},
		"pre-Cancun write then selfdestruct, not refunded (match)": {"shanghai", func(w *pdWorld) []pdSpec {
			return pad(w,
				call(0, w.tools[0], pdWords(pdOpAdd, 0x104, 1), "add"),
				call(1, w.tools[0], pdWords(pdOpDestruct, w.hot[0]), "selfdestruct"))
		}},
		// Pre-Cancun: a CREATE2 child (slot 0 = 1, runtime CALLER
		// SELFDESTRUCT) made in one transaction and destroyed in the next
		// keeps its code and slot in parallel once a later transaction funds
		// the address again.
		"pre-Cancun create2 then selfdestruct": {"shanghai", func(w *pdWorld) []pdSpec {
			return pad(w,
				call(0, w.tools[0], pdWords(pdOpCreate2, 0, 0), "create2"),
				call(1, w.children[0], nil, "child selfdestruct"),
				pdSpec{kind: pdTransfer, sender: 2, to: w.children[0], value: 1000, txType: 2, comment: "refund the destroyed child"})
		}},
		// Cancun and later (EIP-6780): a child created and destroyed in the
		// same transaction, then funded by a later one.
		"create2+selfdestruct in one tx, then refunded, chain-94 rules (match)": {"osaka-netchange", func(w *pdWorld) []pdSpec {
			return pad(w,
				call(0, w.tools[0], pdWords(pdOpCreate2, 0, 1), "create2 and call"),
				pdSpec{kind: pdTransfer, sender: 2, to: w.children[0], value: 1000, txType: 2, comment: "refund the destroyed child"})
		}},
		"write then selfdestruct then refund, chain-94 rules (match)": {"osaka-netchange", func(w *pdWorld) []pdSpec {
			return pad(w,
				call(0, w.tools[0], pdWords(pdOpAdd, 0x104, 1), "add"),
				call(1, w.tools[0], pdWords(pdOpDestruct, w.hot[0]), "selfdestruct"),
				pdSpec{kind: pdTransfer, sender: 2, to: w.tools[0], value: 1000, txType: 2, comment: "refund"})
		}},
		// A failing transaction's SSTORE leaves the slot's value unchanged;
		// when a later transaction of the block touches the same account,
		// serial still hands that slot to the writer and the QMDB root
		// computer (which re-appends it and so moves the root), parallel does
		// not. Blocks without the net-change rule therefore run serial.
		"no-op slot write of a failed tx": {"osaka", func(w *pdWorld) []pdSpec {
			return pad(w,
				call(0, w.tools[2], pdWords(pdOpAddInvalid, 0, 5), "add+invalid"),
				call(1, w.tools[2], pdWords(pdOpAdd, 3, 1), "add on another slot"))
		}},
		"no-op slot write of a failed tx, account not touched again (match)": {"osaka", func(w *pdWorld) []pdSpec {
			return pad(w, call(0, w.tools[2], pdWords(pdOpAddInvalid, 0, 5), "add+invalid"))
		}},
		"no-op slot write of a reverted tx": {"osaka", func(w *pdWorld) []pdSpec {
			return pad(w,
				call(0, w.tools[2], pdWords(pdOpAddRevert, 0, 5), "add+revert"),
				call(1, w.tools[2], pdWords(pdOpAdd, 3, 1), "add on another slot"))
		}},
	}
	// The same two no-op slot write shapes under the net-change rules, where
	// serial drops the slot a failed or reverted transaction left unchanged.
	cases["no-op slot write of a failed tx, net-change rules"] = rcase{"osaka-netchange", cases["no-op slot write of a failed tx"].build}
	cases["no-op slot write of a reverted tx, net-change rules"] = rcase{"osaka-netchange", cases["no-op slot write of a reverted tx"].build}
	names := make([]string, 0, len(cases))
	for n := range cases {
		names = append(names, n)
	}
	sort.Strings(names)
	worlds := map[string]*pdWorld{} // built on the parent test: its database outlives the subtests
	for _, cfg := range []string{"shanghai", "osaka", "osaka-netchange"} {
		worlds[cfg] = pdNewWorld(t, cfg)
	}
	for _, name := range names {
		rc := cases[name]
		t.Run(name, func(t *testing.T) {
			w := worlds[rc.cfg]
			c, d, _ := w.check(t, rc.build(w))
			if c.genErr != nil {
				t.Fatalf("generator: %v", c.genErr)
			}
			if rc.cfg == "shanghai" || rc.cfg == "osaka" {
				// Blocks before Cancun or without the net-change rule run
				// serial (parallelRulesUnsupported): the fallback was taken
				// and the results are equal.
				if c.applicable {
					t.Fatalf("a block under unsupported rules took the parallel path")
				}
			} else if !c.applicable {
				t.Fatalf("block did not take the parallel path")
			}
			if len(d[pdBothErr]) > 0 {
				t.Fatalf("both paths rejected the block, nothing was compared:%s", d)
			}
			t.Logf("worst difference %q:%s", pdWorst(d), d)
			if len(d[pdConsensus]) > 0 || len(d[pdDB]) > 0 {
				t.Errorf("parallel differs from serial")
			}
		})
	}
}

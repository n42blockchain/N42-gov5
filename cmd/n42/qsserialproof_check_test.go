// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// synthResult is the "executed result" of synthetic block t.
func synthResult(t uint64) rawdb.ExecutedResult {
	var r rawdb.ExecutedResult
	r.Root = types.BytesToHash([]byte{1, byte(t), byte(t >> 8)})
	r.ReceiptHash = types.BytesToHash([]byte{2, byte(t), byte(t >> 8)})
	r.GasUsed = 21000 * (t + 1)
	return r
}

// buildHeaders returns the result each header n carries when the chain runs
// with per-height depth depthAt: the result of block n - k(n), genesis (zero
// here) when that is not above 0.
func buildHeaders(to uint64, depthAt func(uint64) int) map[uint64]rawdb.ExecutedResult {
	h := map[uint64]rawdb.ExecutedResult{}
	for n := uint64(1); n <= to; n++ {
		k := uint64(depthAt(n))
		if n > k {
			h[n] = synthResult(n - k)
		}
	}
	return h
}

func runSynthetic(to uint64, chainDepth, checkDepth func(uint64) int, tamperAt uint64) (mismatches int, first string) {
	hdr := buildHeaders(to, chainDepth)
	chk := newSerialProofChecker(checkDepth)
	for n := uint64(1); n <= to; n++ {
		chk.record(n, synthResult(n))
		h := hdr[n]
		if n == tamperAt {
			h.Root[31] ^= 1
		}
		if _, d := chk.checkHeader(n, h); d != "" {
			mismatches++
			if first == "" {
				first = d
			}
		}
	}
	return
}

func TestSerialProofCheckerDepths(t *testing.T) {
	fixed := func(k int) func(uint64) int { return func(uint64) int { return k } }
	// the boundary rule: PREV below FROM, K from FROM on (2 -> 3 at 64).
	bound := func(n uint64) int {
		if n < 64 {
			return 2
		}
		return 3
	}
	// 1 -> 2 at 40: headers 39 and 40 name blocks 38 and 38 (K = PREV+1 repeats one result).
	bound12 := func(n uint64) int {
		if n < 40 {
			return 1
		}
		return 2
	}
	for name, depth := range map[string]func(uint64) int{"k=1": fixed(1), "k=2": fixed(2), "k=3": fixed(3), "2->3@64": bound, "1->2@40": bound12} {
		if m, first := runSynthetic(200, depth, depth, 0); m != 0 {
			t.Fatalf("%s: %d mismatches on an honest chain, first: %s", name, m, first)
		}
		// negative control: one tampered header is caught, at that header.
		m, first := runSynthetic(200, depth, depth, 120)
		if m != 1 || !strings.Contains(first, "header 120") || !strings.Contains(first, "state root") {
			t.Fatalf("%s: tampered header 120 gave %d mismatches, first %q", name, m, first)
		}
	}
	// A fixed offset is wrong across a boundary: checking the 2 -> 3 chain
	// with k=3 everywhere (or k=2 everywhere) must mismatch below/above 64.
	for _, k := range []int{2, 3} {
		if m, _ := runSynthetic(200, bound, fixed(k), 0); m == 0 {
			t.Fatalf("fixed offset k=%d passed a chain with a depth boundary", k)
		}
	}
}

func TestSerialProofTargetAtBoundary(t *testing.T) {
	c := newSerialProofChecker(func(n uint64) int {
		if n < 64 {
			return 2
		}
		return 3
	})
	for n, want := range map[uint64]uint64{10: 8, 62: 60, 63: 61, 64: 61, 65: 62} {
		got, ok := c.target(n)
		if !ok || got != want {
			t.Fatalf("t(%d) = %d,%v want %d", n, got, ok, want)
		}
	}
	if _, ok := c.target(2); ok {
		t.Fatal("header 2 at k=2 names genesis, which is seeded not executed")
	}
}

func TestSerialProofInject(t *testing.T) {
	j, err := parseSerialProofInject("root:77")
	if err != nil || j.kind != "root" || j.n != 77 {
		t.Fatalf("parse: %+v %v", j, err)
	}
	if _, err := parseSerialProofInject("bogus:1"); err == nil {
		t.Fatal("unknown kind accepted")
	}
	r := synthResult(5)
	if got := j.applyResult("header", 77, r); got.Root == r.Root {
		t.Fatal("injection did not tamper the aimed header")
	}
	if got := j.applyResult("header", 78, r); got != r {
		t.Fatal("injection tampered another block")
	}
}

func TestDiffRows(t *testing.T) {
	a := []string{"a=1", "b=2"}
	if d := diffRows("x", a, []string{"b=2", "a=1"}); d != "" {
		t.Fatalf("order must not matter: %s", d)
	}
	if d := diffRows("x", a, []string{"a=1"}); d == "" {
		t.Fatal("missing row not caught")
	}
	if d := diffRows("x", a, []string{"a=1", "b=3"}); d == "" {
		t.Fatal("changed row not caught")
	}
}

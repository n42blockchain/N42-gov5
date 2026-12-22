// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// captureDeferredMismatch swaps the emitter and the dedupe set for the test.
func captureDeferredMismatch(t *testing.T) *[]string {
	t.Helper()
	var lines []string
	prevEmit, prevSeen := deferredMismatchEmit, deferredMismatchLogged
	deferredMismatchEmit = func(line string) { lines = append(lines, line) }
	deferredMismatchLogged = newDeferredMismatchSeen(deferredMismatchDedupeSize)
	t.Cleanup(func() { deferredMismatchEmit, deferredMismatchLogged = prevEmit, prevSeen })
	return &lines
}

func hotstuffExtra(view uint64) []byte {
	extra := make([]byte, 12+96)
	copy(extra, "N42H")
	binary.LittleEndian.PutUint64(extra[4:], view)
	return extra
}

func profile1MismatchConfig() *params.ChainConfig {
	return &params.ChainConfig{
		N42Profile:            params.N42Profile1,
		DeferredExecutionTime: big.NewInt(0),
		PragueTime:            big.NewInt(0),
		HotStuff: &params.HotStuffConfig{
			LeaderTenure: 2,
			Validators:   make([]params.HotStuffValidatorConfig, 4),
		},
	}
}

func TestDeferredMismatchLogLines(t *testing.T) {
	lines := captureDeferredMismatch(t)
	cfg := profile1MismatchConfig()
	parent := &block.Header{Number: uint256.NewInt(9), Time: 100}
	want := rawdb.ExecutedResult{Root: types.Hash{0xaa}, ReceiptHash: types.Hash{0xbb}, GasUsed: 21000, RequestsHash: rawdb.EmptyRequestsHash}
	want.Bloom[0] = 0x01
	carriedReq := types.Hash{0xcc}
	hdr := &block.Header{
		Number:       uint256.NewInt(10),
		Time:         101,
		ParentHash:   types.Hash{0x99},
		Coinbase:     types.Address{0x42},
		Root:         types.Hash{0x11},
		ReceiptHash:  want.ReceiptHash,
		Bloom:        want.Bloom,
		GasUsed:      21001,
		RequestsHash: &carriedReq,
		Extra:        hotstuffExtra(13), // leader (13/2)%4 = 2
	}
	stored := func() (rawdb.ExecutedResult, error) { return want, nil }
	err := checkDeferredHeaderAgainst(cfg, hdr, parent, stored)
	if err == nil {
		t.Fatal("mismatching header must still fail")
	}
	h := hdr.Hash().Hex()
	tail := fmt.Sprintf("coinbase=%s leader_index=2 view=13", hdr.Coinbase.Hex())
	head := fmt.Sprintf("N42_DEFERRED_MISMATCH number=10 hash=%s parent_number=9 parent_hash=%s", h, hdr.ParentHash.Hex())
	exp := []string{
		fmt.Sprintf("%s field=state_root carried=%s own=%s %s", head, hdr.Root.Hex(), want.Root.Hex(), tail),
		fmt.Sprintf("%s field=gas_used carried=21001 own=21000 %s", head, tail),
		fmt.Sprintf("%s field=requests_hash carried=%s own=%s %s", head, carriedReq.Hex(), want.RequestsHash.Hex(), tail),
	}
	if len(*lines) != len(exp) {
		t.Fatalf("got %d lines, want %d:\n%v", len(*lines), len(exp), *lines)
	}
	for i := range exp {
		if (*lines)[i] != exp[i] {
			t.Fatalf("line %d:\n got %s\nwant %s", i, (*lines)[i], exp[i])
		}
	}

	// The second path (vote check vs import) hitting the same block logs
	// nothing new, and the verdict is unchanged.
	if err2 := checkDeferredHeaderAgainst(cfg, hdr, parent, stored); err2 == nil || err2.Error() != err.Error() {
		t.Fatalf("verdict changed: %v vs %v", err2, err)
	}
	if len(*lines) != len(exp) {
		t.Fatalf("dedupe failed: %d lines", len(*lines))
	}
}

func TestDeferredMismatchLogBloomAndUnknownView(t *testing.T) {
	lines := captureDeferredMismatch(t)
	cfg := &params.ChainConfig{DeferredExecutionTime: big.NewInt(0)} // not profile 1
	parent := &block.Header{Number: uint256.NewInt(4), Time: 100}
	want := rawdb.ExecutedResult{Root: types.Hash{1}, ReceiptHash: types.Hash{2}, GasUsed: 5}
	hdr := &block.Header{Number: uint256.NewInt(5), Time: 101, ParentHash: types.Hash{3}, Root: want.Root, ReceiptHash: types.Hash{9}, GasUsed: 5, Extra: []byte("vanity")}
	hdr.Bloom[255] = 0x80
	_ = checkDeferredHeaderAgainst(cfg, hdr, parent, func() (rawdb.ExecutedResult, error) { return want, nil })
	if len(*lines) != 2 {
		t.Fatalf("want receipts_root and logs_bloom lines, got %v", *lines)
	}
	head := fmt.Sprintf("N42_DEFERRED_MISMATCH number=5 hash=%s parent_number=4 parent_hash=%s", hdr.Hash().Hex(), hdr.ParentHash.Hex())
	tail := fmt.Sprintf("coinbase=%s leader_index=unknown view=unknown", hdr.Coinbase.Hex())
	zero := fmt.Sprintf("0x%x", make([]byte, 256))
	carried := fmt.Sprintf("0x%x", hdr.Bloom[:])
	exp := []string{
		fmt.Sprintf("%s field=receipts_root carried=%s own=%s %s", head, hdr.ReceiptHash.Hex(), want.ReceiptHash.Hex(), tail),
		fmt.Sprintf("%s field=logs_bloom carried=%s own=%s %s", head, carried, zero, tail),
	}
	for i := range exp {
		if (*lines)[i] != exp[i] {
			t.Fatalf("line %d:\n got %s\nwant %s", i, (*lines)[i], exp[i])
		}
	}

	// View present but no profile-1 validator set: view known, leader unknown.
	// (a fresh header: Hash is memoized)
	hdr = &block.Header{Number: hdr.Number, Time: hdr.Time, ParentHash: hdr.ParentHash, Root: hdr.Root, ReceiptHash: hdr.ReceiptHash, GasUsed: hdr.GasUsed, Bloom: hdr.Bloom, Extra: hotstuffExtra(7)}
	*lines = nil
	_ = checkDeferredHeaderAgainst(cfg, hdr, parent, func() (rawdb.ExecutedResult, error) { return want, nil })
	if len(*lines) != 2 {
		t.Fatalf("new hash must log again, got %v", *lines)
	}
	if want := "leader_index=unknown view=7"; (*lines)[0][len((*lines)[0])-len(want):] != want {
		t.Fatalf("line %s", (*lines)[0])
	}
}

func TestDeferredMatchLogsNothing(t *testing.T) {
	lines := captureDeferredMismatch(t)
	cfg := profile1MismatchConfig()
	parent := &block.Header{Number: uint256.NewInt(9), Time: 100}
	want := rawdb.ExecutedResult{Root: types.Hash{0xaa}, ReceiptHash: types.Hash{0xbb}, GasUsed: 21000, RequestsHash: rawdb.EmptyRequestsHash}
	rh := want.RequestsHash
	hdr := &block.Header{Number: uint256.NewInt(10), Time: 101, Root: want.Root, ReceiptHash: want.ReceiptHash, GasUsed: want.GasUsed, RequestsHash: &rh, Extra: hotstuffExtra(3)}
	if err := checkDeferredHeaderAgainst(cfg, hdr, parent, func() (rawdb.ExecutedResult, error) { return want, nil }); err != nil {
		t.Fatalf("matching header: %v", err)
	}
	if len(*lines) != 0 {
		t.Fatalf("matching header logged %v", *lines)
	}
}

func TestDeferredMismatchSeenEvictsOldest(t *testing.T) {
	s := newDeferredMismatchSeen(2)
	a := deferredMismatchKey{types.Hash{1}, "gas_used"}
	b := deferredMismatchKey{types.Hash{2}, "gas_used"}
	c := deferredMismatchKey{types.Hash{3}, "gas_used"}
	if !s.firstTime(a) || !s.firstTime(b) || s.firstTime(a) {
		t.Fatal("first insertions / repeat")
	}
	if !s.firstTime(c) { // evicts a
		t.Fatal("c")
	}
	if !s.firstTime(a) || s.firstTime(c) {
		t.Fatal("eviction order")
	}
}

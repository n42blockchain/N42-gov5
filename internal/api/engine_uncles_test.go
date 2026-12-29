package api

import (
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

func TestValidateUncles(t *testing.T) {
	t.Parallel()

	cfg := &params.ChainConfig{}
	chain := map[types.Hash]*block.Header{}
	child := func(parent *block.Header, extra string) *block.Header {
		h := &block.Header{Number: uint256.NewInt(0), Difficulty: uint256.NewInt(1), GasLimit: 5_000_000, Extra: []byte(extra)}
		if parent != nil {
			h.ParentHash, h.Time = ethCompatibleHeaderHash(parent, cfg), parent.Time+1
			h.Number.AddUint64(parent.Number, 1)
		}
		return h
	}
	var line []*block.Header
	for i := 0; i < 10; i++ {
		var parent *block.Header
		if i > 0 {
			parent = line[i-1]
		}
		h := child(parent, "")
		line, chain[ethCompatibleHeaderHash(h, cfg)] = append(line, h), h
	}
	uncle := func(parent int, extra string) *block.Header { return child(line[parent], extra) }
	late := uncle(7, "late")
	late.Time = line[7].Time

	head := child(line[9], "")
	merged := child(line[9], "")
	merged.Difficulty = uint256.NewInt(0)
	for _, tc := range []struct {
		name   string
		header *block.Header
		uncles []*block.Header
		want   string
	}{
		{"none", head, nil, ""},
		{"none after the merge", merged, nil, ""},
		{"nearest and farthest", head, []*block.Header{uncle(8, "a"), uncle(3, "b")}, ""},
		{"too old", head, []*block.Header{uncle(2, "a")}, "not an ancestor"},
		{"sibling", head, []*block.Header{uncle(9, "a")}, "not an ancestor"},
		{"ancestor", head, []*block.Header{line[8]}, "is an ancestor"},
		{"twice", head, []*block.Header{uncle(8, "a"), uncle(8, "a")}, "duplicate"},
		{"three", head, []*block.Header{uncle(8, "a"), uncle(8, "b"), uncle(8, "c")}, "too many"},
		{"bad header", head, []*block.Header{late}, "invalid timestamp"},
		{"after the merge", merged, []*block.Header{uncle(8, "a")}, "after the merge"},
	} {
		blk := block.NewBlock(tc.header, nil).(*block.Block)
		var uncles []block.IHeader
		for _, u := range tc.uncles {
			uncles = append(uncles, u)
		}
		blk.SetUncles(uncles)
		err := validateUncles(blk, func(h types.Hash) *block.Header { return chain[h] }, cfg)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// A proof-of-work block after the merge would mint a miner reward.
func TestValidateExecutionPayloadHeaderRefusesWorkAfterMerge(t *testing.T) {
	t.Parallel()

	header := func(n, difficulty uint64) *block.Header {
		return &block.Header{Number: uint256.NewInt(n), Time: n, Difficulty: uint256.NewInt(difficulty), GasLimit: 5_000_000}
	}
	cfg := &params.ChainConfig{}
	if err := validateExecutionPayloadHeader(header(6, 1), header(5, 1), cfg); err != nil {
		t.Fatal(err)
	}
	if err := validateExecutionPayloadHeader(header(6, 1), header(5, 0), cfg); err == nil {
		t.Fatal("proof of work on a merged parent was accepted")
	}
}

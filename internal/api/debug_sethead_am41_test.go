// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testhooks"
	"github.com/n42blockchain/N42/params"
)

// setHeadRecorder records debug_setHead rewinds reaching the chain.
type setHeadRecorder struct {
	*preciseChainStub
	calls []uint64
}

func (s *setHeadRecorder) SetHead(n uint64) error { s.calls = append(s.calls, n); return nil }

func newSetHeadDebugAPI(chainID uint64, profile1 bool) (*DebugAPI, *setHeadRecorder) {
	cfg := &params.ChainConfig{ChainID: new(big.Int).SetUint64(chainID)}
	if profile1 {
		cfg.N42Profile = params.N42Profile1
	}
	rec := &setHeadRecorder{preciseChainStub: newPreciseChainStub(cfg, nil, makeTestBlock(types.Hash{}, 0, 1))}
	return NewDebugAPI(&API{bc: rec, chainConfig: cfg}), rec
}

// Chain 1144 never serves debug_setHead, in any build (AM41).
func TestDebugSetHeadRefusedOnChain1144(t *testing.T) {
	dbg, rec := newSetHeadDebugAPI(testhooks.ProductionChainID, true)
	if err := dbg.SetHead(hexutil.Uint64(0)); err == nil {
		t.Fatal("debug_setHead served on chain 1144")
	}
	if len(rec.calls) != 0 {
		t.Fatalf("chain rewound on chain 1144: %v", rec.calls)
	}
}

// Non-Profile-1 chains keep debug_setHead, in any build.
func TestDebugSetHeadServedOffProfile1(t *testing.T) {
	dbg, rec := newSetHeadDebugAPI(4242, false)
	if err := dbg.SetHead(hexutil.Uint64(7)); err != nil {
		t.Fatalf("debug_setHead refused on a non-Profile-1 chain: %v", err)
	}
	if len(rec.calls) != 1 || rec.calls[0] != 7 {
		t.Fatalf("rewind calls %v, want [7]", rec.calls)
	}
}

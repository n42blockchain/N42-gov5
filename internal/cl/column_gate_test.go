//go:build n42el

package cl

import (
	"context"
	"errors"
	"testing"

	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
)

type columnTestStore struct {
	*fakeImportStore
	block *cltypes.SignedBeaconBlock
}

func (f columnTestStore) GetBlock(common.Hash) (*cltypes.SignedBeaconBlock, bool) {
	return f.block, f.block != nil
}
func (f columnTestStore) HasEnvelope(root common.Hash) bool { return f.payloads[root] }

func TestColumnGate(t *testing.T) {
	for _, v := range []clparams.StateVersion{clparams.FuluVersion, clparams.GloasVersion} {
		b, _ := testGloasBlock(t, v, 9, common.Hash{})
		b.GetBlobKzgCommitments().Append(&cltypes.KZGCommitment{0xc0})
		root, err := b.Block.HashSSZ()
		if err != nil {
			t.Fatal(err)
		}
		f := columnTestStore{&fakeImportStore{payloads: map[common.Hash]bool{}}, b}
		ready := false
		late, _ := lru.New[common.Hash, bool](64)
		g := &columnGate{columnStore: f, late: late, check: func(_ context.Context, blk *cltypes.SignedBeaconBlock, r common.Hash) error {
			if blk != b || r != root {
				t.Fatal("wrong block")
			}
			if !ready {
				return errors.New("late")
			}
			return nil
		}}
		ctx := t.Context()
		take := func() error { return g.OnBlock(ctx, b, true, true, false) }
		if v == clparams.GloasVersion {
			if err := take(); err != nil || len(f.calls) != 1 {
				t.Fatalf("empty block unavailable: %v", err)
			}
			f.calls = nil
			take = func() error { return g.OnExecutionPayload(ctx, envelopeOf(root), false, true) }
		}
		if err := take(); !errors.Is(err, forkchoice.ErrEIP7594ColumnDataNotAvailable) || len(f.calls) != 0 {
			t.Fatalf("late: %v %v", err, f.calls)
		}
		if v == clparams.GloasVersion {
			g.retryOne(ctx, func(context.Context, common.Hash) error { return errors.New("peer offline") })
			if !late.Contains(root) {
				t.Fatal("lost delayed envelope")
			}
		}
		ready = true
		if err := take(); err != nil || len(f.calls) != 1 {
			t.Fatalf("retry: %v %v", err, f.calls)
		}
	}
}

func TestColumnGateUnknownBlock(t *testing.T) {
	f := columnTestStore{fakeImportStore: &fakeImportStore{payloads: map[common.Hash]bool{}}}
	g := &columnGate{columnStore: f}
	err := g.OnExecutionPayload(t.Context(), envelopeOf(common.Hash{42}), false, true)
	if !errors.Is(err, forkchoice.ErrIgnore) || len(f.calls) != 0 {
		t.Fatalf("forwarded unchecked payload: %v %v", err, f.calls)
	}
}

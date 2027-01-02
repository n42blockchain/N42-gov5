//go:build n42el

package cl

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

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
		importer := &blockImporter{store: g, slotsPerEpoch: 32}
		take := func() error { return importer.takeBlock(ctx, b) }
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

func TestSlowFuluSampleDoesNotBlockImport(t *testing.T) {
	slow, _ := testGloasBlock(t, clparams.FuluVersion, 9, common.Hash{})
	slow.GetBlobKzgCommitments().Append(&cltypes.KZGCommitment{0xc0})
	fast, _ := testGloasBlock(t, clparams.FuluVersion, 10, common.Hash{})
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	gate := &columnGate{columnStore: columnTestStore{&fakeImportStore{}, slow}, check: func(ctx context.Context, _ *cltypes.SignedBeaconBlock, _ common.Hash) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}
	b := &blockImporter{store: gate, slotsPerEpoch: 32}
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() { _ = b.takeBlock(ctx, slow) })
	<-started
	done := make(chan error, 1)
	wg.Go(func() { done <- b.takeBlock(ctx, fast) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow sample blocked an unrelated import")
	}
}

// Before the import of a Fulu block its columns are asked for only if the
// proposer of its slot has signed it.
func TestColumnsOnlyForASignedBlock(t *testing.T) {
	c, fc, steps := openVectorCase(t, "votes", t.TempDir())
	asked := 0
	importer := &blockImporter{slotsPerEpoch: c.cfg.SlotsPerEpoch, store: &columnGate{columnStore: fc, check: func(context.Context, *cltypes.SignedBeaconBlock, common.Hash) error {
		asked++
		return nil
	}}}
	blocks := 0
	for _, s := range steps {
		if s.Tick != nil {
			fc.OnTick(*s.Tick)
		}
		if s.Block == "" {
			continue
		}
		if err := fc.VerifyProposer(c.block(s.Block)); err != nil {
			t.Fatal(err)
		}
		other := c.block(s.Block) // another validator names itself
		other.Block.ProposerIndex++
		if err := fc.VerifyProposer(other); err == nil || err.Error() != "not the proposer of the slot" {
			t.Fatalf("slot %d: %v", other.Block.Slot, err)
		}
		invented := c.block(s.Block)
		invented.GetBlobKzgCommitments().Append(&cltypes.KZGCommitment{0xc0})
		if err := importer.takeBlock(t.Context(), invented); err == nil || asked != 0 {
			t.Fatalf("slot %d: %v, columns asked for %d times", invented.Block.Slot, err, asked)
		}
		if err := importer.takeBlock(t.Context(), c.block(s.Block)); err != nil {
			t.Fatal(err)
		}
		blocks++
	}
	if blocks == 0 {
		t.Fatal("no block in the case")
	}
}

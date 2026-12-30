//go:build n42el

package das

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
)

type samplePeer struct {
	cols          []*cltypes.DataColumnSidecar
	ranges, roots int
}

func (p *samplePeer) SendColumnSidecarsByRangeReqV1(_ context.Context, slot, count uint64, indices []uint64) ([]*cltypes.DataColumnSidecar, string, error) {
	p.ranges++
	return p.cols[:1], "", nil
}
func (p *samplePeer) SendColumnSidecarsByRootIdentifierReq(_ context.Context, req *solid.ListSSZ[*cltypes.DataColumnsByRootIdentifier]) ([]*cltypes.DataColumnSidecar, string, error) {
	p.roots++
	if req.Len() != 1 || req.Get(0).BlockRoot != p.cols[0].BeaconBlockRoot || req.Get(0).Columns.Length() != 7 {
		return nil, "", errors.New("wrong request")
	}
	if p.roots == 1 {
		return nil, "", nil
	}
	return p.cols[1:], "", nil
}

func TestSampleRetry(t *testing.T) {
	cfg := &clparams.MainnetBeaconConfig
	if clparams.GetBeaconConfig() == nil {
		clparams.InitGlobalStaticConfig(cfg, &clparams.CaplinConfig{})
	}
	b := cltypes.NewSignedBeaconBlock(cfg, clparams.GloasVersion)
	b.Block.Slot = 7
	b.GetBlobKzgCommitments().Append(&cltypes.KZGCommitment{0xc0})
	root, err := b.Block.HashSSZ()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := NewColumnPlan([32]byte{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	peer := new(samplePeer)
	for _, idx := range plan.Samples {
		x := cltypes.NewDataColumnSidecarWithVersion(b.Version())
		x.Index = idx
		x.Slot = 7
		x.BeaconBlockRoot = root
		x.Column.Append(new(cltypes.Cell))
		x.KzgProofs.Append(&cltypes.KZGProof{0xc0})
		peer.cols = append(peer.cols, x)
	}
	dir := t.TempDir()
	s, err := NewSampler(plan, dir)
	if err != nil {
		t.Fatal(err)
	}
	// A late failure must not undo a completed sample for the same root.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	slow := stalledPeer{started: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- s.Check(ctx, slow, b, root) }()
	<-slow.started
	if err = s.Check(t.Context(), peer, b, root); err == nil {
		t.Fatal("accepted 1/8")
	}
	for range 2 {
		if err = s.Check(t.Context(), peer, b, root); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("completed sample lost: %v", err)
	}
	if peer.ranges != 1 || peer.roots != 2 {
		t.Fatalf("requests %+v", peer)
	}
	for _, idx := range plan.Samples {
		x, err := s.ReadColumnSidecarByColumnIndex(t.Context(), 7, root, int64(idx))
		if err != nil || (x != nil) != slices.Contains(plan.Custody, idx) {
			t.Fatalf("column %d: %v %v", idx, x != nil, err)
		}
	}
}

type stalledPeer struct {
	started chan struct{}
}

func (p stalledPeer) SendColumnSidecarsByRangeReqV1(ctx context.Context, slot, count uint64, indices []uint64) ([]*cltypes.DataColumnSidecar, string, error) {
	close(p.started)
	<-ctx.Done()
	return nil, "", ctx.Err()
}

func (p stalledPeer) SendColumnSidecarsByRootIdentifierReq(ctx context.Context, _ *solid.ListSSZ[*cltypes.DataColumnsByRootIdentifier]) ([]*cltypes.DataColumnSidecar, string, error) {
	return nil, "", ctx.Err()
}

func TestSamplerIndependentRoots(t *testing.T) {
	cfg := &clparams.MainnetBeaconConfig
	if clparams.GetBeaconConfig() == nil {
		clparams.InitGlobalStaticConfig(cfg, &clparams.CaplinConfig{})
	}
	plan, err := NewColumnPlan([32]byte{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSampler(plan, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	for slot := uint64(1); slot <= 2; slot++ {
		b := cltypes.NewSignedBeaconBlock(cfg, clparams.GloasVersion)
		b.Block.Slot = slot
		b.GetBlobKzgCommitments().Append(&cltypes.KZGCommitment{0xc0})
		root, err := b.Block.HashSSZ()
		if err != nil {
			t.Fatal(err)
		}
		peer := stalledPeer{started: make(chan struct{})}
		wg.Go(func() { _ = s.Check(ctx, peer, b, root) })
		select {
		case <-peer.started:
		case <-time.After(2 * time.Second):
			t.Fatalf("slot %d blocked by another request", slot)
		}
	}
}

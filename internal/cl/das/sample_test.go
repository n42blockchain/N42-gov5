//go:build n42el

package das

import (
	"context"
	"errors"
	"os"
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

// rangePeer holds every column and counts what it is asked.
type rangePeer struct {
	cols          []*cltypes.DataColumnSidecar
	drop          int // columns left out of each range answer
	ranges, roots int
}

func (p *rangePeer) SendColumnSidecarsByRangeReqV1(_ context.Context, slot, count uint64, _ []uint64) (out []*cltypes.DataColumnSidecar, _ string, _ error) {
	p.ranges++
	for _, x := range p.cols {
		if x.Slot >= slot && x.Slot-slot < count {
			out = append(out, x)
		}
	}
	return out[min(p.drop, len(out)):], "", nil
}

func (p *rangePeer) SendColumnSidecarsByRootIdentifierReq(_ context.Context, req *solid.ListSSZ[*cltypes.DataColumnsByRootIdentifier]) (out []*cltypes.DataColumnSidecar, _ string, _ error) {
	p.roots++
	for _, x := range p.cols {
		if x.BeaconBlockRoot == req.Get(0).BlockRoot {
			for i := range req.Get(0).Columns.Length() {
				if req.Get(0).Columns.Get(i) == x.Index {
					out = append(out, x)
				}
			}
		}
	}
	return out, "", nil
}

// 64 blocks with blobs: one request for 8 blocks, by root only for what was left
// out, and no file before a block is checked.
func TestPrefetchRequests(t *testing.T) {
	cfg := &clparams.MainnetBeaconConfig
	if clparams.GetBeaconConfig() == nil {
		clparams.InitGlobalStaticConfig(cfg, &clparams.CaplinConfig{})
	}
	plan, err := NewColumnPlan([32]byte{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var blocks []*cltypes.SignedBeaconBlock
	var cols []*cltypes.DataColumnSidecar
	for slot := uint64(1); slot <= 64; slot++ {
		b := cltypes.NewSignedBeaconBlock(cfg, clparams.GloasVersion)
		b.Block.Slot = slot
		b.GetBlobKzgCommitments().Append(&cltypes.KZGCommitment{0xc0})
		root, err := b.Block.HashSSZ()
		if err != nil {
			t.Fatal(err)
		}
		blocks = append(blocks, b)
		for _, idx := range plan.Samples {
			x := cltypes.NewDataColumnSidecarWithVersion(b.Version())
			x.Index, x.Slot, x.BeaconBlockRoot = idx, slot, root
			x.Column.Append(new(cltypes.Cell))
			x.KzgProofs.Append(&cltypes.KZGProof{0xc0})
			cols = append(cols, x)
		}
	}
	for _, c := range []struct {
		name                string
		prefetch            bool
		drop, ranges, roots int
	}{{"one by one", false, 0, 64, 0}, {"by range", true, 0, 8, 0}, {"short answers", true, 1, 8, 8}} {
		t.Run(c.name, func(t *testing.T) {
			s, err := NewSampler(plan, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			peer := &rangePeer{cols: cols, drop: c.drop}
			for part := range slices.Chunk(blocks, 8) {
				if c.prefetch {
					s.Prefetch(t.Context(), peer, part)
				}
				if files, _ := os.ReadDir(s.dir); len(files) != int(part[0].Block.Slot-1)*len(plan.Custody) {
					t.Fatalf("%d files before the blocks from slot %d were checked", len(files), part[0].Block.Slot)
				}
				for _, b := range append(part, part...) { // the second time nothing is asked again
					root, _ := b.Block.HashSSZ()
					if err := s.Check(t.Context(), peer, b, root); err != nil {
						t.Fatal(err)
					}
				}
			}
			if peer.ranges != c.ranges || peer.roots != c.roots {
				t.Fatalf("%d by range, %d by root", peer.ranges, peer.roots)
			}
		})
	}
}

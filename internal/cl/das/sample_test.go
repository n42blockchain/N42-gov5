//go:build n42el

package das

import (
	"context"
	"errors"
	"slices"
	"testing"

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
	if err = s.Check(t.Context(), peer, b, root); err == nil {
		t.Fatal("accepted 1/8")
	}
	for range 2 {
		if err = s.Check(t.Context(), peer, b, root); err != nil {
			t.Fatal(err)
		}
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

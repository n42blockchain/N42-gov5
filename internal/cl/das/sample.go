//go:build n42el

package das

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/persistence/blob_storage"
)

type ColumnClient interface {
	SendColumnSidecarsByRangeReqV1(context.Context, uint64, uint64, []uint64) ([]*cltypes.DataColumnSidecar, string, error)
	SendColumnSidecarsByRootIdentifierReq(context.Context, *solid.ListSSZ[*cltypes.DataColumnsByRootIdentifier]) ([]*cltypes.DataColumnSidecar, string, error)
}

type Sampler struct {
	blob_storage.NoopColumnStore
	plan    ColumnPlan
	dir     string
	mu      sync.Mutex
	missing *lru.Cache[common.Hash, []uint64]
}

func NewSampler(plan ColumnPlan, dir string) (*Sampler, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	missing, err := lru.New[common.Hash, []uint64](256)
	if err != nil {
		return nil, err
	}
	return &Sampler{plan: plan, dir: dir, missing: missing}, nil
}

// Check runs outside fork choice. A cache miss (including after restart)
// requires fresh proofs. Only the custody subset is kept on disk.
func (s *Sampler) Check(ctx context.Context, peer ColumnClient, b *cltypes.SignedBeaconBlock, root common.Hash) error {
	if c := b.GetBlobKzgCommitments(); c == nil || c.Len() == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	want, known := s.missing.Get(root)
	if !known {
		want = slices.Clone(s.plan.Samples)
	}
	if len(want) == 0 {
		return nil
	}
	take := func(cols []*cltypes.DataColumnSidecar) error {
		if err := verifyColumns(b, root, want, cols); err != nil {
			return err
		}
		for _, x := range cols {
			if slices.Contains(s.plan.Custody, x.Index) {
				if err := s.save(b.Block.Slot, root, x); err != nil {
					return err
				}
			}
			i := slices.Index(want, x.Index)
			want = slices.Delete(want, i, i+1)
			s.missing.Add(root, want)
		}
		return nil
	}
	if !known {
		cols, _, err := peer.SendColumnSidecarsByRangeReqV1(ctx, b.Block.Slot, 1, want)
		if err == nil && take(cols) == nil && len(want) == 0 {
			return nil
		}
	}
	id := cltypes.NewDataColumnsByRootIdentifier()
	id.BlockRoot = root
	for _, i := range want {
		id.Columns.Append(i)
	}
	req := solid.NewDynamicListSSZ[*cltypes.DataColumnsByRootIdentifier](1)
	req.Append(id)
	cols, _, err := peer.SendColumnSidecarsByRootIdentifierReq(ctx, req)
	if err != nil {
		return err
	}
	if err := take(cols); err != nil {
		return err
	}
	if len(want) > 0 {
		return fmt.Errorf("awaiting %d data columns", len(want))
	}
	return nil
}

func (s *Sampler) path(slot uint64, root common.Hash, index uint64) string {
	return filepath.Join(s.dir, fmt.Sprintf("%d-%x-%d.ssz", slot, root[:], index))
}

func (s *Sampler) save(slot uint64, root common.Hash, x *cltypes.DataColumnSidecar) error {
	buf, err := x.EncodeSSZ([]byte{byte(x.Version())})
	if err != nil {
		return err
	}
	path := s.path(slot, root, x.Index)
	if err := os.WriteFile(path+".tmp", buf, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (s *Sampler) ReadColumnSidecarByColumnIndex(ctx context.Context, slot uint64, root common.Hash, index int64) (*cltypes.DataColumnSidecar, error) {
	if !slices.Contains(s.plan.Custody, uint64(index)) {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	buf, err := os.ReadFile(s.path(slot, root, uint64(index)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(buf) == 0 {
		return nil, errors.New("empty data column file")
	}
	x := new(cltypes.DataColumnSidecar)
	if err := x.DecodeSSZ(buf[1:], int(buf[0])); err != nil {
		return nil, err
	}
	return x, nil
}

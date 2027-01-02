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
	"sync/atomic"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/n42blockchain/N42/internal/cl/clparams"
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
	floor   atomic.Uint64
	mu      sync.Mutex
	held    map[uint64][]*cltypes.DataColumnSidecar // by slot, unchecked: see Prefetch
	missing *lru.Cache[common.Hash, []uint64]
}

func NewSampler(plan ColumnPlan, dir string) (*Sampler, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// Only at startup, before any writers run, can we safely remove the
	// numbered temporary files left by an interrupted save.
	if err := removeColumnFiles(context.Background(), dir, tempColumnName.MatchString); err != nil {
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
	if err := ctx.Err(); err != nil {
		return err
	}
	want, known := s.remaining(root, nil)
	if len(want) == 0 {
		return nil
	}
	take := func(cols []*cltypes.DataColumnSidecar, err error) error {
		if err == nil {
			err = verifyColumns(b, root, want, cols)
		}
		if err == nil {
			for _, x := range cols {
				if slices.Contains(s.plan.Custody, x.Index) {
					if err = s.save(b.Block.Slot, root, x); err != nil {
						break
					}
				}
			}
		}
		if err != nil {
			cols = nil
		}
		want, _ = s.remaining(root, cols)
		if len(want) == 0 {
			return nil
		}
		return err
	}
	if !known {
		s.mu.Lock()
		cols, held := s.held[b.Block.Slot]
		delete(s.held, b.Block.Slot)
		s.mu.Unlock()
		var err error
		if !held {
			cols, _, err = peer.SendColumnSidecarsByRangeReqV1(ctx, b.Block.Slot, 1, want)
		}
		if take(cols, err) == nil && len(want) == 0 {
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	id := cltypes.NewDataColumnsByRootIdentifier()
	id.BlockRoot = root
	for _, i := range want {
		id.Columns.Append(i)
	}
	req := solid.NewDynamicListSSZ[*cltypes.DataColumnsByRootIdentifier](1)
	req.Append(id)
	cols, _, err := peer.SendColumnSidecarsByRootIdentifierReq(ctx, req)
	if err := take(cols, err); err != nil {
		return err
	}
	if len(want) > 0 {
		return fmt.Errorf("awaiting %d data columns", len(want))
	}
	return nil
}

// Prefetch asks for the samples of a few blocks with one request and holds the
// answer in memory in place of the last one. Nothing of it is checked or kept on
// disk before Check is called for its block.
func (s *Sampler) Prefetch(ctx context.Context, peer ColumnClient, blocks []*cltypes.SignedBeaconBlock) {
	held := make(map[uint64][]*cltypes.DataColumnSidecar)
	var first, last uint64
	for _, b := range blocks {
		if c := b.GetBlobKzgCommitments(); c != nil && c.Len() > 0 {
			if len(held) == 0 {
				first = b.Block.Slot
			}
			last = b.Block.Slot
			held[last] = nil
		}
	}
	if len(held) < 2 { // Check asks for a single block just as well
		return
	}
	cols, _, err := peer.SendColumnSidecarsByRangeReqV1(ctx, first, last-first+1, s.plan.Samples)
	if err != nil {
		return
	}
	for _, x := range cols {
		slot := x.Slot
		if h := x.SignedBlockHeader; h != nil && h.Header != nil && x.Version() < clparams.GloasVersion {
			slot = h.Header.Slot
		}
		if _, asked := held[slot]; asked {
			held[slot] = append(held[slot], x)
		}
	}
	s.mu.Lock()
	s.held = held
	s.mu.Unlock()
}

// Merge against the latest set, not the snapshot used for the request.
// A concurrent check may already have supplied some or all of these indices.
func (s *Sampler) remaining(root common.Hash, verified []*cltypes.DataColumnSidecar) ([]uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want, known := s.missing.Get(root)
	if !known {
		want = s.plan.Samples
	}
	want = slices.Clone(want)
	for _, x := range verified {
		if i := slices.Index(want, x.Index); i >= 0 {
			want = slices.Delete(want, i, i+1)
		}
	}
	if len(verified) > 0 {
		s.missing.Add(root, want)
	}
	return want, known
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
	// Concurrent checks of the same root need distinct temporary files.
	// We do not fsync this cache. A power loss can leave a short file;
	// a failed decode prevents serving it and restart requires fresh proofs.
	f, err := os.CreateTemp(s.dir, ".column-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(buf); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	if slot < s.floor.Load() {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *Sampler) ReadColumnSidecarByColumnIndex(ctx context.Context, slot uint64, root common.Hash, index int64) (*cltypes.DataColumnSidecar, error) {
	if slot < s.floor.Load() || !slices.Contains(s.plan.Custody, uint64(index)) {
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

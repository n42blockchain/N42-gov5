//go:build n42el

package cl

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/depshim/freezeblocks"
	"github.com/n42blockchain/N42/lib/kv"
)

// anchorBlock holds the block of the start state. Fork choice has only its header,
// but a peer may ask for it: it is the oldest block the node says it has.
type anchorBlock struct {
	freezeblocks.NoopBeaconSnapshotReader
	root  common.Hash
	block atomic.Pointer[cltypes.SignedBeaconBlock]
}

func (a *anchorBlock) ReadBlockByRoot(_ context.Context, _ kv.Tx, root common.Hash) (*cltypes.SignedBeaconBlock, error) {
	if root != a.root {
		return nil, nil
	}
	return a.block.Load(), nil
}

// fetch asks the peers until one gives the block. The root does not cover the
// signature, so valid checks that.
func (a *anchorBlock) fetch(ctx context.Context, every time.Duration, byRoot func(context.Context, common.Hash) ([]*cltypes.SignedBeaconBlock, error), valid func(*cltypes.SignedBeaconBlock) bool) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		blocks, err := byRoot(ctx, a.root)
		if err != nil || len(blocks) != 1 {
			continue
		}
		if root, err := blocks[0].Block.HashSSZ(); err == nil && root == a.root && valid(blocks[0]) {
			a.block.Store(blocks[0])
			return
		}
	}
}

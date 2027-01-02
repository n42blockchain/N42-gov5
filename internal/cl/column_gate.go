//go:build n42el

package cl

import (
	"context"
	"fmt"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
)

type columnStore interface {
	importStore
	envelopeStore
	GetBlock(common.Hash) (*cltypes.SignedBeaconBlock, bool)
}

// Keep network requests outside fork choice's lock. Range sync and gossip
// share this gate, including the parent payload fetched during a walk back.
type columnGate struct {
	columnStore
	check func(context.Context, *cltypes.SignedBeaconBlock, common.Hash) error
	fetch func(context.Context, []*cltypes.SignedBeaconBlock) // columns of a few blocks at once, ahead of check
	late  *lru.Cache[common.Hash, bool]
}

func (g *columnGate) checkBlock(ctx context.Context, b *cltypes.SignedBeaconBlock) error {
	if b.Version() == clparams.FuluVersion && b.GetBlobKzgCommitments().Len() > 0 {
		root, err := b.Block.HashSSZ()
		if err != nil {
			return err
		}
		if err = g.VerifyProposer(b); err != nil {
			return err
		}
		if err = g.check(ctx, b, root); err != nil {
			return fmt.Errorf("%w: %w", forkchoice.ErrEIP7594ColumnDataNotAvailable, err)
		}
	}
	return nil
}

func (g *columnGate) OnExecutionPayload(ctx context.Context, env *cltypes.SignedExecutionPayloadEnvelope, checkDA, validate bool) error {
	if env != nil && env.Message != nil {
		root := env.Message.BeaconBlockRoot
		b, ok := g.GetBlock(root)
		// Do not delegate an unchecked envelope if its block arrives between
		// this lookup and the store acquiring its lock.
		if !ok || b == nil || b.Version() < clparams.GloasVersion {
			return forkchoice.ErrIgnore
		}
		if g.HasEnvelope(root) {
			return nil
		}

		if err := g.check(ctx, b, root); err != nil {
			g.late.Add(root, true)
			return fmt.Errorf("%w: %w", forkchoice.ErrEIP7594ColumnDataNotAvailable, err)
		}
	}
	return g.columnStore.OnExecutionPayload(ctx, env, checkDA, validate)
}

// Retry at the tip even without a child. Keep only roots, never unvalidated
// envelopes. A child requiring its parent also retries through fetchEnvelope.
func (g *columnGate) retry(ctx context.Context, fetch func(context.Context, common.Hash) error) {
	ticker := time.NewTicker(blockSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			g.retryOne(ctx, fetch)
		}
	}
}

func (g *columnGate) retryOne(ctx context.Context, fetch func(context.Context, common.Hash) error) {
	root, _, ok := g.late.RemoveOldest()
	if !ok || g.HasEnvelope(root) {
		return
	}
	if _, known := g.GetBlock(root); known && fetch(ctx, root) != nil {
		g.late.Add(root, true)
	}
}

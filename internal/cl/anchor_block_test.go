//go:build n42el

package cl

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
)

func TestAnchorBlock(t *testing.T) {
	block := func(slot uint64, signature byte) []*cltypes.SignedBeaconBlock {
		b := cltypes.NewSignedBeaconBlock(&clparams.MainnetBeaconConfig, clparams.Phase0Version)
		b.Block.Slot, b.Signature[0] = slot, signature
		return []*cltypes.SignedBeaconBlock{b}
	}
	root, err := block(5, 1)[0].Block.HashSSZ()
	require.NoError(t, err)
	a := &anchorBlock{root: root}
	asked := 0
	a.fetch(t.Context(), time.Millisecond, func(_ context.Context, r common.Hash) ([]*cltypes.SignedBeaconBlock, error) {
		require.Equal(t, a.root, r)
		held, err := a.ReadBlockByRoot(t.Context(), nil, root)
		require.NoError(t, err)
		require.Nil(t, held)
		asked++
		switch asked {
		case 1:
			return nil, errors.New("no peers")
		case 2:
			return nil, nil
		case 3:
			return block(6, 1), nil // another block
		case 4:
			return block(5, 9), nil // a wrong signature
		}
		return block(5, 1), nil
	}, func(b *cltypes.SignedBeaconBlock) bool { return b.Signature[0] == 1 })
	require.Equal(t, 5, asked)
	held, err := a.ReadBlockByRoot(t.Context(), nil, root)
	require.NoError(t, err)
	require.Equal(t, uint64(5), held.Block.Slot)
	held, err = a.ReadBlockByRoot(t.Context(), nil, common.Hash{1})
	require.NoError(t, err)
	require.Nil(t, held)
}
